package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The lab replays past jobs. Every step is stored once under a label, so a
// score can be recomputed, and new steps added, without paying again.

func (j Job) resultPath(label string) string {
	return filepath.Join(storeDir(), "results", j.ID, label+".json")
}

// memo runs f once ever: v is read back from disk when the label exists.
func (j Job) memo(label string, v any, f func() error) error {
	p := j.resultPath(label)
	if b, err := os.ReadFile(p); err == nil {
		return json.Unmarshal(b, v)
	}
	var err error
	for try := range 3 {
		if err = f(); err == nil {
			os.MkdirAll(filepath.Dir(p), 0o700)
			return writeJSON(p, v)
		}
		time.Sleep(time.Duration(20*(try+1)) * time.Second)
	}
	return fmt.Errorf("%s %s: %w", j.ID, label, err)
}

func cached[T any](j Job, label string, f func() (T, error)) (T, error) {
	var v T
	err := j.memo(label, &v, func() (err error) { v, err = f(); return })
	return v, err
}

func load[T any](j Job, label string) (T, bool) {
	var v T
	b, err := os.ReadFile(j.resultPath(label))
	return v, err == nil && json.Unmarshal(b, &v) == nil
}

// split "claude-haiku-5-5@high" into model and effort.
func modelOf(s string) (string, string) {
	m, e, _ := strings.Cut(s, "@")
	switch m {
	case "haiku":
		m = "claude-haiku-5-5"
	case "sonnet":
		m = "claude-sonnet-5-6"
	case "opus":
		m = "claude-opus-5-6"
	}
	return m, e
}

// labSolve runs one attempt, its free gate, and the hidden judge.
func labSolve(j Job, who, run string) error {
	label := "solve-" + who + "-" + run
	m, e := modelOf(who)
	a, err := cached(j, label, func() (Attempt, error) {
		return solve(j.base(), j.Request, j.lang(), m, e, "", "", 6, true)
	})
	if err != nil {
		return err
	}
	g, err := cached(j, label+".gate", func() (Gate, error) { return gate(j.base(), a.Patch, j.lang()) })
	if err != nil {
		return err
	}
	v, err := cached(j, label+".judge", func() (Verdict, error) { return j.judge(a.Patch) })
	if err != nil {
		return err
	}
	fmt.Printf("%-18s %-24s gate=%-5v right=%-5v $%.3f %3.0fs %d turns %s\n", j.ID, label, g.OK, v.Right, a.Cost, a.Seconds, a.Turns, a.Stop)
	return nil
}

func labReview(j Job, solved, who, run string) error {
	a, ok := load[Attempt](j, solved)
	if !ok {
		return errors.New(j.ID + ": no attempt " + solved)
	}
	m, e := modelOf(who)
	label := solved + ".review-" + who + "-" + run
	r, err := cached(j, label, func() (Review, error) {
		return review(j.base(), a.Patch, j.Request, j.lang(), m, e, "", true)
	})
	if err != nil {
		return err
	}
	v, _ := load[Verdict](j, solved+".judge")
	fmt.Printf("%-18s %-50s says=%-6s truth=%-5v $%.3f %3.0fs\n", j.ID, label, r.Verdict(), v.Right, r.Cost, r.Seconds)
	return nil
}

// spent adds up everything ever paid for in the store.
func spent() (total float64, by map[string]float64) {
	by = map[string]float64{}
	filepath.WalkDir(filepath.Join(storeDir(), "results"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		var r struct {
			Cost  float64
			Model string
		}
		if b, err := os.ReadFile(p); err == nil && json.Unmarshal(b, &r) == nil && r.Cost > 0 {
			total += r.Cost
			by[r.Model] += r.Cost
		}
		return nil
	})
	return
}

// Trial is one replay of the whole product on one past job.
type Trial struct {
	Outcome
	Right bool `json:"right"` // the landed tests' word on the delivered change
}

func (p Policy) label(run string) string { return "trial-" + p.key() + "-" + run }

func labTrial(j Job, p Policy, run string) error {
	r := Runner{Tree: j.base(), Request: j.Request, Run: run, Lang: j.lang(), Isolated: true, Memo: j.memo}
	o, err := r.Do(p)
	if err != nil {
		return err
	}
	v, err := j.judge(o.Patch)
	if err != nil {
		return err
	}
	t := Trial{o, v.Right}
	fmt.Printf("%-18s by=%-5s right=%-5v $%.3f %d steps\n", j.ID, o.By, v.Right, o.Cost, len(o.Steps))
	return writeJSON(j.resultPath(p.label(run)), t)
}

// score prints the comparison the whole program stands or falls by.
func score(set string, p Policy, runs []string) error {
	jobs, err := loadJobs(set)
	if err != nil {
		return err
	}
	line := func(name string, right, n int, cost float64) {
		if n > 0 {
			fmt.Printf("%-34s finished %3d of %3d (%5.1f%%)  $%.3f a job\n", name, right, n, 100*float64(right)/float64(n), cost/float64(n))
		}
	}
	for _, who := range []string{p.Top, "sonnet", p.Cheap} {
		right, n, cost := 0, 0, 0.0
		for _, j := range jobs {
			for _, run := range runs {
				a, ok := load[Attempt](j, "solve-"+who+"-"+run)
				v, ok2 := load[Verdict](j, "solve-"+who+"-"+run+".judge")
				if ok && ok2 {
					n++
					cost += a.Cost
					if v.Right {
						right++
					}
				}
			}
		}
		line(who+" alone", right, n, cost)
	}
	right, n, passed, wrong, cost := 0, 0, 0, 0, 0.0
	for _, j := range jobs {
		for _, run := range runs {
			t, ok := load[Trial](j, p.label(run))
			if !ok {
				continue
			}
			n++
			cost += t.Cost
			if t.Right {
				right++
			}
			if t.Passed {
				passed++
				if !t.Right {
					wrong++
					fmt.Println("  wrong work passed:", j.ID, "run", run)
				}
			}
		}
	}
	line("cheap first, checked", right, n, cost)
	fmt.Printf("check passed %d of %d; %d of those were wrong\n", passed, n, wrong)
	return nil
}
