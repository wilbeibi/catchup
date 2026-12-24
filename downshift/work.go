package main

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"
)

const solvePrompt = `Do this job in the repository in the current directory. You are working alone: nobody can answer questions, and there is no network.

%s

How to work:
- Read the project's own instructions (AGENTS.md, CLAUDE.md, README) and the code around the change first, and follow their conventions.
- Do everything the request asks, including any names, strings and formats it gives, exactly as written.
- Add or update tests for the new behaviour. Never weaken, skip or delete a test to make it pass; change an existing test only where the request changes what it checks.
- Before finishing, run every test (%s) and then go through the request sentence by sentence, checking each against what the code now does. Fix what you find.
- Leave your work uncommitted in the working tree.`

const repairPrompt = `

A previous attempt at this job was rejected. It is not in this directory; you start from the original code. What was wrong with it:
%s`

const fixPrompt = `

The job is already done in this directory, uncommitted (see "git diff HEAD"), but a careful reviewer found the problems below. Confirm each one by running it, fix it at its cause, and add a test for it. Leave out a problem only if it is truly wrong. Look for the same mistake elsewhere in the change. Do not otherwise rework what is there.
%s`

const reviewPrompt = `Someone else did the job below in this repository. Their change is uncommitted: see it with "git diff HEAD" (new files are already staged, so "git diff --cached HEAD" shows everything). Assume it contains a mistake until you have shown otherwise.

THE JOB
%s

%s

Decide whether the change does the job completely and correctly.
1. List each separate thing the job requires, including each exact name, string and format, and every situation the job's wording covers though it gives no example.
2. For each, do not trust the author's tests or reading alone: write a small test or command of your own that would fail if it were wrong, with inputs the author did not use, and run it (tests run with: %s). Look hardest at edge cases, at the other places in the code that need the same change, at existing behaviour that must not change, and at tests the author altered.
3. Report as a problem only a break you saw happen, of a requirement of the job or of behaviour that existed before. Not style, missing tests, documentation wording, behaviour the job leaves open, or faults that were there before the change.

Rate each problem:
- "serious": the change does not do what was asked, or breaks something that worked. A maintainer who asked for this would hit it in ordinary use, or a test written from the job's own words would catch it. A wrong or misplaced name, string, format, default or exit code is always serious, and so is existing behaviour or output that changed without being asked for.
- "corner": it needs unusual input or conditions that neither the job nor the existing code gives any sign of caring about.

For each, give the requirement, the input, what happened and what should have happened. List as "open" any requirement you could not prove either way.`

const reviewSchema = `{"type":"object","properties":{"checked":{"type":"array","items":{"type":"object","properties":{"requirement":{"type":"string"},"how":{"type":"string"},"holds":{"type":"boolean"}},"required":["requirement","how","holds"]}},"problems":{"type":"array","items":{"type":"object","properties":{"severity":{"type":"string","enum":["serious","corner"]},"what":{"type":"string"}},"required":["severity","what"]}},"open":{"type":"array","items":{"type":"string"}}},"required":["checked","problems","open"]}`

// Attempt is one try at a job by one model.
type Attempt struct {
	Reply
	Patch string `json:"patch"`
}

// Problem is one break a reviewer demonstrated.
type Problem struct {
	Severity string `json:"severity"`
	What     string `json:"what"`
}

// Review is one reviewer's answer about one attempt.
type Review struct {
	Reply
	Problems []Problem `json:"problems,omitempty"`
	Open     []string  `json:"open,omitempty"`
	Done     bool      `json:"done"` // a complete answer came back
}

// Verdict is "wrong" on any serious break, "corner" on lesser ones only, and
// "unsure" when the reviewer gave no usable answer: that never counts as a pass.
func (v Review) Verdict() string {
	verdict := "right"
	for _, p := range v.Problems {
		if p.Severity != "corner" {
			return "wrong"
		}
		verdict = "corner"
	}
	if !v.Done {
		return "unsure"
	}
	return verdict
}

// Gate is the free part of the check: does the work build and pass its tests.
type Gate struct {
	OK  bool   `json:"ok"`
	Why string `json:"why,omitempty"`
}

func solve(tree, request string, l Lang, model, effort, feedback, onto string, budget float64, isolated bool) (Attempt, error) {
	ws, err := workspace(tree, onto)
	defer os.RemoveAll(ws)
	if err != nil {
		return Attempt{}, err
	}
	p := fmt.Sprintf(solvePrompt, request, l.Run)
	if onto != "" {
		git(ws, "add", "-A")
		p += fmt.Sprintf(fixPrompt, feedback)
	} else if feedback != "" {
		p += fmt.Sprintf(repairPrompt, feedback)
	}
	r, err := Ask{Model: model, Effort: effort, Prompt: p, Dir: ws, Budget: budget}.Run(isolated)
	if err != nil {
		return Attempt{Reply: r}, err
	}
	patch, err := takeDiff(ws)
	return Attempt{Reply: r, Patch: patch}, err
}

func gate(tree, patch string, l Lang) (Gate, error) {
	if strings.TrimSpace(patch) == "" {
		return Gate{Why: "nothing was changed"}, nil
	}
	ws, err := workspace(tree, patch)
	defer os.RemoveAll(ws)
	if err != nil {
		return Gate{}, err
	}
	if r := l.Test(ws); !r.OK {
		// A test that already failed before the change is not the change's fault.
		before, err := workspace(tree, "")
		defer os.RemoveAll(before)
		if err != nil {
			return Gate{}, err
		}
		old := l.Test(before)
		var broke []string
		for t, ok := range r.Tests {
			if was, had := old.Tests[t]; !ok && (!had || was) {
				broke = append(broke, t)
			}
		}
		if len(broke) > 0 || len(r.Tests) == 0 {
			return Gate{Why: "tests fail: " + strings.Join(broke, ", ") + "\n" + tail(r.Out, 3000)}, nil
		}
	}
	return Gate{OK: true}, nil
}

func review(tree, patch, request string, l Lang, model, effort, focus string, isolated bool) (Review, error) {
	ws, err := workspace(tree, patch)
	defer os.RemoveAll(ws)
	if err != nil {
		return Review{}, err
	}
	if _, err := git(ws, "add", "-A"); err != nil {
		return Review{}, err
	}
	r, err := Ask{Model: model, Effort: effort, Prompt: fmt.Sprintf(reviewPrompt, request, focus, l.Run),
		Dir: ws, Schema: reviewSchema, Budget: 1.5, Timeout: 15 * time.Minute}.Run(isolated)
	v := Review{}
	if err == nil && r.Stop == "" && json.Unmarshal(r.Data, &v) == nil {
		v.Done = true
	}
	v.Reply = r
	return v, err
}
