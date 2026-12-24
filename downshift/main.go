package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	fs := flag.NewFlagSet(os.Args[1], flag.ExitOnError)
	par := fs.Int("j", 3, "how many to run at once")
	maxLines := fs.Int("max-lines", 500, "largest change to mine, in source lines")
	set := fs.String("jobs", "", "comma-separated job ids; empty for all")
	model := fs.String("model", "haiku", "model, optionally with @effort")
	run := fs.String("run", "1", "label of this repetition")
	cut := fs.String("cut", "", "split: jobs from this date on are held out")
	of := fs.String("of", "", "attempt to review, such as solve-haiku-1")
	pj := fs.String("policy", "", "policy as JSON; empty for the default")
	days := fs.Int("days", 14, "report: age at which a job counts")
	share := fs.Int("control", 10, "run: percent of jobs sent straight to the top model")
	fs.Parse(os.Args[2:])
	pol := defaultPolicy
	if *pj != "" {
		if err := json.Unmarshal([]byte(*pj), &pol); err != nil {
			fmt.Fprintln(os.Stderr, "downshift: -policy:", err)
			os.Exit(2)
		}
	}
	var err error
	switch os.Args[1] {
	case "mine":
		for _, r := range fs.Args() {
			if err = mine(r, *maxLines, *par); err != nil {
				break
			}
		}
	case "calibrate":
		err = eachJob(*set, *par, func(j Job) error {
			was := len(j.Must)
			why, err := j.calibrate()
			if err != nil {
				return err
			}
			if why != "" {
				fmt.Println("drop", j.ID, why)
				return os.Rename(j.dir, filepath.Join(storeDir(), "dropped-"+j.ID))
			}
			if was != len(j.Must) {
				fmt.Println(j.ID, was, "->", len(j.Must))
			}
			return j.save()
		})
	case "split":
		err = eachJob("", 1, func(j Job) error {
			if j.Set == "" {
				j.Set = "held"
				if j.Date < *cut {
					j.Set = "tune"
				}
			}
			return j.save()
		})
	case "word":
		m, _ := modelOf(*model)
		err = eachJob(*set, *par, func(j Job) error {
			if j.Request != "" {
				return nil
			}
			_, err := cached(j, "word", func() (Reply, error) { c, err := j.word(m); return Reply{Model: m, Cost: c}, err })
			return err
		})
	case "solve":
		err = eachJob(*set, *par, func(j Job) error { return labSolve(j, *model, *run) })
	case "review":
		err = eachJob(*set, *par, func(j Job) error { return labReview(j, *of, *model, *run) })
	case "plant":
		err = eachJob(*set, *par, func(j Job) error { return labPlant(j, *of, *run, 12) })
	case "trial":
		err = eachJob(*set, *par, func(j Job) error { return labTrial(j, pol, *run) })
	case "score":
		err = score(*set, pol, strings.Split(*run, ","))
	case "report":
		err = report(*days)
	case "run":
		if fs.NArg() != 1 {
			usage()
		}
		control := rand.IntN(100) < *share
		err = live(".", fs.Arg(0), pol, control, "")
	case "spent":
		t, by := spent()
		fmt.Printf("$%.2f %v\n", t, by)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "downshift:", err)
		os.Exit(1)
	}
}

func eachJob(set string, par int, f func(Job) error) error {
	jobs, err := loadJobs(set)
	if err != nil {
		return err
	}
	return parallel(par, jobs, f)
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: downshift mine <repo>...")
	os.Exit(2)
}
