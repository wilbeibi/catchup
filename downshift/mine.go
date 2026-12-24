package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// Job is one past change with a known right answer. The answer lives beside it
// in answer/ and base/ holds the code before the change.
type Job struct {
	ID      string   `json:"id"`
	Repo    string   `json:"repo"`
	Commit  string   `json:"commit"`
	Date    string   `json:"date"`
	Lang    string   `json:"lang"`
	Title   string   `json:"title"`
	Message string   `json:"message"`
	Lines   int      `json:"lines"` // source lines changed, tests excluded
	Must    []string `json:"must"`  // tests that pass with the real change, every time
	New     []string `json:"new"`   // the ones among them that fail without it
	Request string   `json:"request,omitempty"`
	Source  string   `json:"source,omitempty"` // where the request's words come from
	Set     string   `json:"set,omitempty"`    // "tune" or "held", fixed before any model tried it
	dir     string
}

func (j Job) base() string   { return filepath.Join(j.dir, "base") }
func (j Job) answer() string { return filepath.Join(j.dir, "answer") }
func (j Job) lang() Lang     { return langs[j.Lang] }

func (j Job) save() error { return writeJSON(filepath.Join(j.dir, "job.json"), j) }

func writeJSON(p string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(p, append(b, '\n'), 0o600)
}

func loadJobs(set string) ([]Job, error) {
	ps, _ := filepath.Glob(filepath.Join(storeDir(), "jobs", "*", "job.json"))
	var jobs []Job
	for _, p := range ps {
		var j Job
		b, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(b, &j); err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		j.dir = filepath.Dir(p)
		if set == "" || j.Set == set || strings.Contains(","+set+",", ","+j.ID+",") {
			jobs = append(jobs, j)
		}
	}
	sort.Slice(jobs, func(a, b int) bool { return jobs[a].Date < jobs[b].Date })
	return jobs, nil
}

// mine turns each commit that changed both code and tests into a job, and
// keeps it only if the tests really tell the change from its absence.
func mine(repo string, maxLines, par int) error {
	repo, _ = filepath.Abs(repo)
	out, err := git(repo, "log", "--no-merges", "--format=%H%x09%cs%x09%s")
	if err != nil {
		return err
	}
	name := filepath.Base(repo)
	return parallel(par, strings.Split(strings.TrimSpace(out), "\n"), func(line string) error {
		f := strings.SplitN(line, "\t", 3)
		id := name + "-" + f[0][:7]
		dir := filepath.Join(storeDir(), "jobs", id)
		if _, err := os.Stat(dir); err == nil {
			return nil
		}
		why, err := mineOne(repo, id, dir, f[0], f[1], f[2], maxLines)
		if err != nil {
			why = "error: " + err.Error()
		}
		if why != "" {
			os.RemoveAll(dir)
			if why != "no tests" {
				fmt.Printf("skip %s %-50.50s %s\n", id, f[2], why)
			}
			return nil
		}
		fmt.Printf("keep %s %s\n", id, f[2])
		return nil
	})
}

func mineOne(repo, id, dir, commit, date, title string, maxLines int) (string, error) {
	if _, err := git(repo, "rev-parse", "-q", "--verify", commit+"^"); err != nil {
		return "first commit", nil
	}
	j := Job{ID: id, Repo: filepath.Base(repo), Commit: commit, Date: date, Title: title, dir: dir}
	stat, err := git(repo, "show", "--numstat", "--format=", commit)
	if err != nil {
		return "", err
	}
	if err := export(repo, commit, j.answer()); err != nil {
		return "", err
	}
	l, ok := detectLang(j.answer())
	if !ok {
		return "no tests", nil
	}
	j.Lang = l.Name
	tests := false
	for _, s := range strings.Split(strings.TrimSpace(stat), "\n") {
		f := strings.Split(s, "\t")
		if len(f) < 3 {
			continue
		}
		switch ext := filepath.Ext(f[2]); {
		case l.isTest.MatchString(f[2]):
			tests = true
		case ext == ".go" || ext == ".rs" || ext == ".py" || ext == "":
			a, _ := strconv.Atoi(f[0])
			d, _ := strconv.Atoi(f[1])
			j.Lines += a + d
			tests = tests || ext == ".rs"
		}
	}
	if !tests || j.Lines == 0 {
		return "no tests", nil
	}
	if j.Lines > maxLines {
		return fmt.Sprintf("too large (%d lines)", j.Lines), nil
	}
	if err := export(repo, commit+"^", j.base()); err != nil {
		return "", err
	}
	j.Message, _ = git(repo, "log", "-1", "--format=%B", commit)
	for _, d := range []string{j.base(), j.answer()} {
		c := exec.Command("bash", "-c", l.Fetch)
		c.Dir = d
		if out, err := c.CombinedOutput(); err != nil {
			return "", fmt.Errorf("fetch: %v: %s", err, tail(string(out), 300))
		}
	}
	if why, err := j.calibrate(); why != "" || err != nil {
		return why, err
	}
	return "", j.save()
}

// calibrate finds which landed tests can judge this job.
func (j *Job) calibrate() (string, error) {
	j.Must, j.New = nil, nil
	// Three runs of the real change: a test that ever fails there is not a judge.
	pass := map[string]int{}
	ws, err := workspace(j.answer(), "")
	defer os.RemoveAll(ws)
	if err != nil {
		return "", err
	}
	for range 3 {
		for t, ok := range j.lang().Test(ws).Tests {
			if ok {
				pass[t]++
			}
		}
	}
	without, err := j.judgeTree(j.base(), "")
	if err != nil {
		return "", err
	}
	for t, n := range pass {
		if n == 3 {
			j.Must = append(j.Must, t)
			if !without.Tests[t] {
				j.New = append(j.New, t)
			}
		}
	}
	sort.Strings(j.Must)
	sort.Strings(j.New)
	if len(j.New) == 0 {
		return "tests pass without the change", nil
	}
	return "", nil
}

// judgeTree runs the landed tests against a tree plus a patch.
func (j Job) judgeTree(tree, patch string) (TestRun, error) {
	ws, err := workspace(tree, patch)
	defer os.RemoveAll(ws)
	if err != nil {
		return TestRun{}, err
	}
	if err := j.lang().putTests(ws, j.answer()); err != nil {
		return TestRun{}, err
	}
	return j.lang().Test(ws), nil
}

// Verdict of the landed tests on one patch.
type Verdict struct {
	Right  bool     `json:"right"`
	Failed []string `json:"failed,omitempty"`
	Out    string   `json:"out,omitempty"`
}

func (j Job) judge(patch string) (Verdict, error) {
	r, err := j.judgeTree(j.base(), patch)
	if err != nil {
		return Verdict{}, err
	}
	v := Verdict{Right: true}
	for _, t := range j.Must {
		if !r.Tests[t] {
			v.Right = false
			v.Failed = append(v.Failed, t)
		}
	}
	if !v.Right {
		v.Out = r.Out
	}
	return v, nil
}

func parallel[T any](n int, items []T, f func(T) error) error {
	var wg sync.WaitGroup
	var mu sync.Mutex
	var first error
	sem := make(chan struct{}, max(n, 1))
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if err := f(it); err != nil {
				mu.Lock()
				if first == nil {
					first = err
				}
				mu.Unlock()
				fmt.Fprintln(os.Stderr, "error:", err)
			}
		}()
	}
	wg.Wait()
	return first
}
