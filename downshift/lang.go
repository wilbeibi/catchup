package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Lang knows how to find and run the tests of one kind of repository.
type Lang struct {
	Name   string
	Run    string // command that runs every test
	Fetch  string // command that downloads dependencies, run once with network
	isTest *regexp.Regexp
	parse  func([]byte) map[string]bool
}

var langs = map[string]Lang{
	"go": {"go", "go test -count=1 -json ./... 2>&1", "go mod download",
		regexp.MustCompile(`_test\.go$|(^|/)testdata/`), parseGo},
	"rust": {"rust", "cargo test --offline --no-fail-fast 2>&1", "cargo fetch",
		regexp.MustCompile(`(^|/)tests/`), parseRust},
	"python": {"python", "python3 -m pytest -q -rA -p no:cacheprovider --tb=short 2>&1", "true",
		regexp.MustCompile(`(^|/)tests?/|(^|/)test_[^/]*\.py$|_test\.py$`), parsePytest},
}

func detectLang(dir string) (Lang, bool) {
	for _, m := range []struct{ file, lang string }{{"go.mod", "go"}, {"Cargo.toml", "rust"}, {"pyproject.toml", "python"}, {"setup.py", "python"}} {
		if _, err := os.Stat(filepath.Join(dir, m.file)); err == nil {
			return langs[m.lang], true
		}
	}
	if g, _ := filepath.Glob(filepath.Join(dir, "test*", "test_*.py")); len(g) > 0 {
		return langs["python"], true
	}
	return Lang{}, false
}

// TestRun is the result of one full test run. OK means everything that ran passed.
type TestRun struct {
	Tests map[string]bool `json:"tests"`
	OK    bool            `json:"ok"`
	Out   string          `json:"out"`
}

func (l Lang) Test(dir string) TestRun {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	c := offline(ctx, dir, "set -o pipefail; "+l.Run)
	var b bytes.Buffer
	c.Stdout, c.Stderr = &b, &b
	err := c.Run()
	r := TestRun{Tests: l.parse(b.Bytes()), Out: readable(b.Bytes())}
	r.OK = err == nil && len(r.Tests) > 0
	for _, ok := range r.Tests {
		r.OK = r.OK && ok
	}
	return r
}

func parseGo(b []byte) map[string]bool {
	m := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(b))
	sc.Buffer(nil, 1<<26)
	for sc.Scan() {
		var e struct{ Action, Package, Test string }
		if json.Unmarshal(sc.Bytes(), &e) != nil || strings.Contains(e.Test, "/") {
			continue
		}
		if e.Test == "" {
			if e.Action == "fail" {
				m[e.Package+"::(package)"] = false
			}
			continue
		}
		switch e.Action {
		case "pass":
			m[e.Package+"::"+e.Test] = true
		case "fail":
			m[e.Package+"::"+e.Test] = false
		}
	}
	return m
}

var (
	rustRunning = regexp.MustCompile(`Running (?:unittests )?(\S+)`)
	rustTest    = regexp.MustCompile(`^test (\S+)(?: - should panic)? \.\.\. (ok|FAILED)`)
	pyTest      = regexp.MustCompile(`^(PASSED|FAILED|ERROR|SUBFAILED\(.*\)) (\S+)`)
)

func parseRust(b []byte) map[string]bool {
	m, bin := map[string]bool{}, ""
	for _, line := range strings.Split(string(b), "\n") {
		if r := rustRunning.FindStringSubmatch(line); r != nil {
			bin = r[1]
		} else if r := rustTest.FindStringSubmatch(line); r != nil {
			m[bin+"::"+r[1]] = r[2] == "ok"
		}
	}
	return m
}

func parsePytest(b []byte) map[string]bool {
	m := map[string]bool{}
	for _, line := range strings.Split(string(b), "\n") {
		if r := pyTest.FindStringSubmatch(line); r != nil {
			was, seen := m[r[2]]
			m[r[2]] = r[1] == "PASSED" && (was || !seen) // one failing subtest fails the test
		}
	}
	return m
}

// readable turns `go test -json` back into plain text and keeps the useful end.
func readable(b []byte) string {
	var o strings.Builder
	for _, line := range strings.Split(string(b), "\n") {
		var e struct{ Action, Output string }
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &e) == nil {
			if s := strings.TrimSpace(e.Output); s == "" || strings.HasPrefix(s, "=== ") || strings.HasPrefix(s, "--- PASS") || strings.HasPrefix(s, "ok ") || strings.HasPrefix(s, "? ") || s == "PASS" {
				continue
			}
			o.WriteString(e.Output)
		} else if !strings.HasSuffix(line, "... ok") && !strings.HasPrefix(line, "PASSED ") {
			o.WriteString(line + "\n")
		}
	}
	return tail(o.String(), 5000)
}

var rustMod = regexp.MustCompile(`(?m)^#\[cfg\(test\)\]\n(?:#\[[^\n]*\]\n)*(?:pub(?:\(crate\))? )?mod \w+ \{`)

// splitInline separates a Rust file into code and its trailing test module.
func splitInline(src string) (code, tests string) {
	if loc := rustMod.FindStringIndex(src); loc != nil {
		return src[:loc[0]], src[loc[0]:]
	}
	return src, ""
}
