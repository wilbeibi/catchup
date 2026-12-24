package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Policy says who works, who checks, and who takes over.
type Policy struct {
	Cheap   string   `json:"cheap"`   // model@effort
	Review  []string `json:"review"`  // every one must say "right"
	Repairs int      `json:"repairs"` // cheap retries after a failed check
	Top     string   `json:"top"`
}

var defaultPolicy = Policy{Cheap: "haiku", Review: []string{"haiku@high"}, Repairs: 3, Top: "opus"}

func (p Policy) key() string {
	b, _ := json.Marshal(p)
	return fmt.Sprintf("%x", sha256.Sum256(b))[:8]
}

// Step is one paid or free action, as printed on the receipt.
type Step struct {
	What    string  `json:"what"`
	Model   string  `json:"model,omitempty"`
	Result  string  `json:"result"`
	Cost    float64 `json:"cost"`
	Seconds float64 `json:"seconds,omitempty"`
}

// Outcome is one finished job: a change, who made it and what it cost.
type Outcome struct {
	By     string  `json:"by"`     // "cheap" or "top"
	Passed bool    `json:"passed"` // the check passed the cheap work
	Steps  []Step  `json:"steps"`
	Cost   float64 `json:"cost"`
	Patch  string  `json:"patch"`
}

// Runner does one job from a clean tree. memo stores each step; the lab uses it
// to replay without paying twice, so what is scored is this same code.
type Runner struct {
	Tree, Request, Run string
	Lang               Lang
	Isolated           bool
	Memo               func(label string, v any, f func() error) error
	Log                func(Step)
}

func (r Runner) step(o *Outcome, s Step) {
	o.Steps = append(o.Steps, s)
	o.Cost += s.Cost
	if r.Log != nil {
		r.Log(s)
	}
}

func (r Runner) try(o *Outcome, what, label, who, feedback, onto string) (Attempt, Gate, error) {
	m, e := modelOf(who)
	var a Attempt
	if err := r.Memo(label, &a, func() (err error) {
		a, err = solve(r.Tree, r.Request, r.Lang, m, e, feedback, onto, 6, r.Isolated)
		return
	}); err != nil {
		return a, Gate{}, err
	}
	var g Gate
	if err := r.Memo(label+".gate", &g, func() (err error) { g, err = gate(r.Tree, a.Patch, r.Lang); return }); err != nil {
		return a, g, err
	}
	res := "tests pass"
	if !g.OK {
		res = "tests fail"
	}
	r.step(o, Step{what, m, res, a.Cost, a.Seconds})
	return a, g, nil
}

func (r Runner) reviews(o *Outcome, label string, a Attempt, who []string) (problems []string, pass bool, err error) {
	rs, errs := make([]Review, len(who)), make([]error, len(who))
	seen, wg := map[string]int{}, sync.WaitGroup{}
	for i, w := range who {
		seen[w]++
		n := seen[w]
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, e := modelOf(w)
			errs[i] = r.Memo(fmt.Sprintf("%s.review-%s-%d", label, w, n), &rs[i], func() (err error) {
				rs[i], err = review(r.Tree, a.Patch, r.Request, r.Lang, m, e, "", r.Isolated)
				return
			})
		}()
	}
	wg.Wait()
	pass = true
	for i, v := range rs {
		if errs[i] != nil {
			return nil, false, errs[i]
		}
		r.step(o, Step{"check", v.Model, v.Verdict(), v.Cost, v.Seconds})
		pass = pass && (v.Verdict() == "right" || v.Verdict() == "corner")
		for _, p := range v.Problems {
			problems = append(problems, p.Severity+": "+p.What)
		}
	}
	return problems, pass, nil
}

// Do runs the job: cheap work, strict check, and the top model only if the
// check fails. The top model starts from clean code plus what was wrong.
func (r Runner) Do(p Policy) (Outcome, error) {
	var o Outcome
	feedback, onto := "", ""
	if p.Cheap != "" {
		label := "solve-" + p.Cheap + "-" + r.Run
		for try := 0; try <= p.Repairs; try++ {
			what := "work"
			if try > 0 {
				what, label = "repair", fmt.Sprintf("solve-%s-%s.repair-%s-%d", p.Cheap, r.Run, Policy{Cheap: p.Cheap, Review: p.Review}.key(), try)
			}
			a, g, err := r.try(&o, what, label, p.Cheap, feedback, onto)
			if err != nil {
				return o, err
			}
			onto = a.Patch
			if !g.OK {
				feedback = g.Why
				continue
			}
			problems, pass, err := r.reviews(&o, label, a, p.Review)
			if err != nil {
				return o, err
			}
			if pass {
				o.By, o.Passed, o.Patch = "cheap", true, a.Patch
				return o, nil
			}
			feedback = "- " + strings.Join(problems, "\n- ")
		}
	}
	// The label names the feedback, so a different failure is a different run.
	label := "solve-" + p.Top + "-" + r.Run
	if feedback != "" {
		label += fmt.Sprintf(".after-%x", sha256.Sum256([]byte(feedback)))[:15]
	}
	a, _, err := r.try(&o, "top model", label, p.Top, feedback, "")
	o.By, o.Patch = "top", a.Patch
	return o, err
}

// Receipt is what the person keeps for each real job.
type Receipt struct {
	Outcome
	Time    time.Time `json:"time"`
	Repo    string    `json:"repo"`
	Base    string    `json:"base"`
	Request string    `json:"request"`
	Control bool      `json:"control"` // sent straight to the top model, to compare
	Why     string    `json:"why,omitempty"`
}

// live does a real job in the person's repository and leaves the change
// uncommitted there, or on failure to apply, as a patch file.
func live(repo, request string, p Policy, control bool, why string) error {
	repo, err := git(repo, "rev-parse", "--show-toplevel")
	if err != nil {
		return err
	}
	repo = strings.TrimSpace(repo)
	if st, _ := git(repo, "status", "--porcelain"); st != "" {
		return fmt.Errorf("commit or stash your changes first, so the result is one clean change:\n%s", st)
	}
	head, _ := git(repo, "rev-parse", "HEAD")
	head = strings.TrimSpace(head)
	l, ok := detectLang(repo)
	if !ok {
		return fmt.Errorf("no Go, Rust or Python tests found in %s, so work here cannot be checked", repo)
	}
	tree, err := os.MkdirTemp(workDir(), "tree-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tree)
	if err := export(repo, head, tree); err != nil {
		return err
	}
	if control {
		p.Cheap = ""
	}
	r := Runner{Tree: tree, Request: request, Run: "1", Lang: l,
		Memo: func(_ string, _ any, f func() error) error { return f() },
		Log: func(s Step) {
			fmt.Printf("  %-10s %-18s %-11s $%.3f\n", s.What, s.Model, s.Result, s.Cost)
		}}
	o, err := r.Do(p)
	if err != nil {
		return err
	}
	rc := Receipt{o, time.Now(), repo, head, request, control, why}
	dir := filepath.Join(storeDir(), "receipts")
	os.MkdirAll(dir, 0o700)
	name := filepath.Join(dir, rc.Time.UTC().Format("20060102T150405.000"))
	if err := writeJSON(name+".json", rc); err != nil {
		return err
	}
	fmt.Printf("done by the %s model for $%.3f; receipt %s.json\n", o.By, o.Cost, name)
	if err := applyPatch(repo, o.Patch); err != nil {
		os.WriteFile(name+".patch", []byte(o.Patch), 0o600)
		return fmt.Errorf("the change did not apply and is saved in %s.patch: %w", name, err)
	}
	return nil
}

// report compares real jobs with the control group: cost for each job whose
// change is still in place after the given number of days.
func report(days int) error {
	ps, _ := filepath.Glob(filepath.Join(storeDir(), "receipts", "*.json"))
	sort.Strings(ps)
	type group struct {
		jobs, old, kept int
		cost, oldCost   float64
	}
	g := map[bool]*group{false: {}, true: {}}
	for _, p := range ps {
		var r Receipt
		b, err := os.ReadFile(p)
		if err != nil || json.Unmarshal(b, &r) != nil {
			return fmt.Errorf("unreadable receipt %s", p)
		}
		x := g[r.Control]
		x.jobs++
		x.cost += r.Cost
		if time.Since(r.Time) >= time.Duration(days)*24*time.Hour {
			x.old++
			x.oldCost += r.Cost
			if stillThere(r.Repo, r.Patch) {
				x.kept++
			}
		}
	}
	for _, c := range []bool{false, true} {
		x, name := g[c], "cheap first"
		if c {
			name = "control"
		}
		per := "no job is old enough yet"
		if x.kept > 0 {
			per = fmt.Sprintf("$%.3f for each job still in place", x.oldCost/float64(x.kept))
		}
		fmt.Printf("%-12s %d jobs, $%.2f; %d of %d still in place after %d days; %s\n", name, x.jobs, x.cost, x.kept, x.old, days, per)
	}
	return nil
}

// stillThere says whether at least half of the lines a patch added are still
// in the files it touched.
func stillThere(repo, patch string) bool {
	var file string
	var added, kept int
	have := map[string]bool{}
	for _, line := range strings.Split(patch, "\n") {
		if f, ok := strings.CutPrefix(line, "+++ b/"); ok {
			file = f
			have = map[string]bool{}
			text, _ := git(repo, "show", "HEAD:"+file)
			for _, s := range strings.Split(text, "\n") {
				have[strings.TrimSpace(s)] = true
			}
		} else if s, ok := strings.CutPrefix(line, "+"); ok && file != "" && len(strings.TrimSpace(s)) > 3 {
			added++
			if have[strings.TrimSpace(s)] {
				kept++
			}
		}
	}
	return added > 0 && kept*2 >= added
}
