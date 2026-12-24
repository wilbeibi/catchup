package main

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Planted mistakes measure the check on far more wrong work than turns up by
// itself. Each is right work with one small mechanical break and without the
// author's tests, kept only when the old tests pass and the landed ones fail.

var breaks = []struct {
	name     string
	from, to string
}{
	{"flipped equality", " == ", " != "}, {"flipped inequality", " != ", " == "},
	{"wrong boundary", " < ", " <= "}, {"wrong boundary", " > ", " >= "},
	{"wrong boundary", " <= ", " < "}, {"wrong boundary", " >= ", " > "},
	{"condition too wide", " && ", " || "}, {"condition too narrow", " || ", " && "},
	{"off by one", "+1", ""}, {"off by one", "-1", ""},
	{"wrong flag", "true", "false"}, {"wrong flag", "false", "true"},
	{"condition too wide", " and ", " or "}, {"condition too narrow", " or ", " and "},
}

var (
	quoted    = regexp.MustCompile(`"[^"\\%]{4,}"`)
	droppable = regexp.MustCompile(`^\s*[\w.\[\]*&]+(\(.*\)|\s*(\+=|=|\|=)\s*[^{(]+);?$`)
)

// breakLine returns the ways one line can be made wrong.
func breakLine(s string) map[string]string {
	out := map[string]string{}
	t := strings.TrimSpace(s)
	if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(t, "#") || strings.HasPrefix(t, `"""`) {
		return out
	}
	for _, b := range breaks {
		if strings.Contains(s, b.from) {
			out[b.name] = strings.Replace(s, b.from, b.to, 1)
		}
	}
	if q := quoted.FindString(s); q != "" {
		out["wrong text"] = strings.Replace(s, q, q[:len(q)-2]+`"`, 1)
	}
	if droppable.MatchString(s) {
		out["missing step"] = ""
	}
	return out
}

func labPlant(j Job, of, run string, tries int) error {
	a, ok := load[Attempt](j, of)
	v, ok2 := load[Verdict](j, of+".judge")
	label := "plant-" + run
	if !ok || !ok2 || !v.Right || exists(j.resultPath(label)) {
		return nil
	}
	ws, err := workspace(j.base(), a.Patch)
	defer os.RemoveAll(ws)
	if err != nil {
		return err
	}
	if err := j.lang().putTests(ws, j.base()); err != nil {
		return err
	}
	type spot struct {
		file, name, to string
		line           int
	}
	var spots []spot
	file, n := "", 0
	for _, s := range strings.Split(a.Patch, "\n") {
		switch {
		case strings.HasPrefix(s, "+++ b/"):
			file = s[6:]
		case strings.HasPrefix(s, "@@"):
			fmt.Sscanf(s[strings.Index(s, "+"):], "+%d", &n)
			n--
		case strings.HasPrefix(s, "+"):
			n++
			ext := filepath.Ext(file)
			if (ext == ".go" || ext == ".rs" || ext == ".py") && !j.lang().isTest.MatchString(file) {
				for name, to := range breakLine(s[1:]) {
					spots = append(spots, spot{file, name, to, n})
				}
			}
		case strings.HasPrefix(s, " "):
			n++
		}
	}
	rand.Shuffle(len(spots), func(a, b int) { spots[a], spots[b] = spots[b], spots[a] })
	for i, s := range spots[:min(len(spots), tries)] {
		p := filepath.Join(ws, s.file)
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		lines := strings.Split(string(b), "\n")
		if s.line > len(lines) {
			continue
		}
		was := lines[s.line-1]
		lines[s.line-1] = s.to
		os.WriteFile(p, []byte(strings.Join(lines, "\n")), 0o644)
		patch, err := takeDiff(ws)
		os.WriteFile(p, b, 0o644)
		if err != nil {
			return err
		}
		g, err := gate(j.base(), patch, j.lang())
		if err != nil || !g.OK {
			continue
		}
		jv, err := j.judge(patch)
		if err != nil || jv.Right {
			continue
		}
		at := Attempt{Patch: patch}
		at.Text = fmt.Sprintf("%s at %s:%d: %q became %q", s.name, s.file, s.line, strings.TrimSpace(was), strings.TrimSpace(s.to))
		at.Model = "none"
		fmt.Printf("%-18s %s after %d tries: %s\n", j.ID, label, i+1, clip(at.Text, 160))
		if err := writeJSON(j.resultPath(label+".gate"), g); err != nil {
			return err
		}
		if err := writeJSON(j.resultPath(label+".judge"), jv); err != nil {
			return err
		}
		return writeJSON(j.resultPath(label), at)
	}
	fmt.Printf("%-18s no usable mistake among %d\n", j.ID, len(spots))
	return nil
}
