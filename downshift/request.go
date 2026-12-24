package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const writeRequest = `Below is a change that a maintainer made to their repository: the commit message, the code diff, and the diff of the tests that landed with it.

Write the request the maintainer would have typed to a coding agent BEFORE the change existed, so that the agent could do this job from the old code.

Rules:
- Say what must be true afterwards, in the maintainer's own words where the commit message has them. Do not say how to implement it: no algorithms, no hints about which existing lines are wrong unless the message itself says so.
- The work will be judged by the tests below, which the agent will never see. So state every fact those tests rely on that a competent engineer could not work out from the old code: exact names, signatures and file or package locations of anything new or renamed that the tests call, exact output strings, formats of external data, limits, exit codes. Give these plainly under a final "Interface" heading; leave the heading out when there is nothing to list.
- Include behaviour of the change that tests do not cover, if the message states it.
- Never mention hidden tests, the commit, or that this already happened.

COMMIT MESSAGE
%s

CODE DIFF
%s

TEST DIFF
%s`

const auditRequest = `You are auditing whether a coding job is fair. This directory holds the old code. An engineer will get only the old code and the REQUEST below, and will be judged by the NEW TESTS below without ever seeing them.

For each new or changed assertion in the tests, decide whether an engineer who follows the request and reads the old code would satisfy it, or whether the test relies on something neither the request nor the code reveals: a name, a signature, an exact string, a format detail, a choice between equally sensible behaviours. Check names against the old code with your tools. Report only facts that are truly missing, each as a sentence that could be added to the request, without explaining how to implement anything. An empty list means the job is fair.

These tests must pass: %s

REQUEST
%s

NEW TESTS (diff)
%s`

const auditSchema = `{"type":"object","properties":{"missing":{"type":"array","items":{"type":"string"}}},"required":["missing"]}`

// testDiff is the part of the real change that is tests; codeDiff the rest.
func (j Job) diffs() (code, tests string, err error) {
	ws, err := workspace(j.base(), "")
	defer os.RemoveAll(ws)
	if err != nil {
		return "", "", err
	}
	if err := j.lang().putTests(ws, j.answer()); err != nil {
		return "", "", err
	}
	if tests, err = takeDiff(ws); err != nil {
		return "", "", err
	}
	if _, err := git(ws, "commit", "-q", "--allow-empty", "-m", "tests"); err != nil {
		return "", "", err
	}
	if err := eachFile(ws, func(rel string) error { return os.Remove(filepath.Join(ws, rel)) }); err != nil {
		return "", "", err
	}
	if err := eachFile(j.answer(), func(rel string) error {
		b, err := os.ReadFile(filepath.Join(j.answer(), rel))
		if err != nil {
			return err
		}
		os.MkdirAll(filepath.Dir(filepath.Join(ws, rel)), 0o755)
		return os.WriteFile(filepath.Join(ws, rel), b, 0o644)
	}); err != nil {
		return "", "", err
	}
	if _, err := git(ws, "add", "-A"); err != nil {
		return "", "", err
	}
	code, err = git(ws, "diff", "--cached", "HEAD")
	return code, tests, err
}

// word gives the job its request, then audits it until nothing is missing.
// It never sees how any model does on the job.
func (j Job) word(model string) (cost float64, err error) {
	code, tests, err := j.diffs()
	if err != nil {
		return 0, err
	}
	r, err := Ask{Model: model, Dir: workDir(), NoTools: true, Budget: 2,
		Prompt: fmt.Sprintf(writeRequest, j.Message, clip(code, 120000), clip(tests, 120000)) + "\n\nReply with the request text only."}.Run(false)
	cost += r.Cost
	if err != nil {
		return cost, err
	}
	j.Request, j.Source = strings.TrimSpace(r.Text), "commit message"
	for round := range 3 {
		ws, err := workspace(j.base(), "")
		if err != nil {
			return cost, err
		}
		a, err := Ask{Model: model, Dir: ws, ReadOnly: true, Schema: auditSchema, Budget: 3,
			Prompt: fmt.Sprintf(auditRequest, strings.Join(j.New, ", "), j.Request, clip(tests, 120000))}.Run(true)
		os.RemoveAll(ws)
		cost += a.Cost
		if err != nil {
			return cost, err
		}
		var miss struct{ Missing []string }
		if err := json.Unmarshal(a.Data, &miss); err != nil {
			return cost, fmt.Errorf("%s: audit: %w", j.ID, err)
		}
		if len(miss.Missing) == 0 {
			return cost, j.save()
		}
		if round == 2 {
			break
		}
		j.Request += "\n\n" + strings.Join(miss.Missing, "\n")
	}
	j.Source = "unfair" // still guesswork after two repairs: never scored
	return cost, j.save()
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "\n[cut]"
	}
	return s
}
