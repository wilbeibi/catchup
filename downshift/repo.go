package main

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

func storeDir() string { return envDir("DOWNSHIFT_STORE", ".downshift") }
func workDir() string  { return envDir("DOWNSHIFT_WORK", ".cache/downshift") }

func envDir(key, def string) string {
	d := os.Getenv(key)
	if d == "" {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, def)
	}
	os.MkdirAll(d, 0o700)
	return d
}

func git(dir string, args ...string) (string, error) {
	c := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=downshift", "-c", "user.email=downshift@localhost", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=/dev/null"}, args...)...)
	var errb strings.Builder
	c.Stderr = &errb
	out, err := c.Output()
	if err != nil {
		return string(out), fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(errb.String()))
	}
	return string(out), nil
}

// export writes the files of one revision to a new directory, with no history.
func export(repo, rev, dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	c := exec.Command("bash", "-c", `set -o pipefail; git -C "$0" archive "$1" | tar -x -C "$2"`, repo, rev, dst)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("export %s: %v: %s", rev, err, out)
	}
	return nil
}

// workspace makes a scratch copy of a tree as a one-commit repository, so the
// agent sees no history and its change is exactly `git diff`.
func workspace(tree, patch string) (string, error) {
	ws, err := os.MkdirTemp(workDir(), "ws-")
	if err != nil {
		return "", err
	}
	if out, err := exec.Command("cp", "-a", tree+"/.", ws).CombinedOutput(); err != nil {
		return ws, fmt.Errorf("copy: %v: %s", err, out)
	}
	for _, a := range [][]string{{"init", "-q"}, {"add", "-A", "-f"}, {"commit", "-q", "--allow-empty", "-m", "base"}} {
		if _, err := git(ws, a...); err != nil {
			return ws, err
		}
	}
	seed(ws)
	return ws, applyPatch(ws, patch)
}

// seed gives a Rust workspace its own copy of already compiled dependencies.
// A shared target directory would let one workspace test another's binary.
func seed(ws string) {
	if _, err := os.Stat(filepath.Join(ws, "Cargo.toml")); err != nil {
		return
	}
	os.WriteFile(filepath.Join(ws, ".git/info/exclude"), []byte("/target\n"), 0o644)
	if from := filepath.Join(workDir(), "cargo-seed"); exists(from) {
		exec.Command("cp", "-a", "--reflink=auto", from, filepath.Join(ws, "target")).Run()
	}
}

func exists(p string) bool { _, err := os.Stat(p); return err == nil }

func applyPatch(ws, patch string) error {
	if patch == "" {
		return nil
	}
	c := exec.Command("git", "-C", ws, "apply", "--whitespace=nowarn", "-")
	c.Stdin = strings.NewReader(patch)
	if out, err := c.CombinedOutput(); err != nil {
		return fmt.Errorf("apply: %v: %s", err, tail(string(out), 400))
	}
	return nil
}

// takeDiff returns the workspace's whole change since its base commit.
func takeDiff(ws string) (string, error) {
	if _, err := git(ws, "add", "-A"); err != nil {
		return "", err
	}
	root, err := git(ws, "rev-list", "--max-parents=0", "HEAD")
	if err != nil {
		return "", err
	}
	return git(ws, "diff", "--cached", "--binary", strings.Fields(root)[0])
}

// putTests replaces every test in the workspace with the ones from a tree.
func (l Lang) putTests(ws, from string) error {
	if err := eachFile(ws, func(rel string) error {
		if l.isTest.MatchString(rel) {
			return os.Remove(filepath.Join(ws, rel))
		}
		return nil
	}); err != nil {
		return err
	}
	return eachFile(from, func(rel string) error {
		b, err := os.ReadFile(filepath.Join(from, rel))
		if err != nil {
			return err
		}
		dst := filepath.Join(ws, rel)
		if l.isTest.MatchString(rel) {
			os.MkdirAll(filepath.Dir(dst), 0o755)
			st, _ := os.Stat(filepath.Join(from, rel))
			return os.WriteFile(dst, b, st.Mode())
		}
		if l.Name == "rust" && strings.HasSuffix(rel, ".rs") {
			if _, tests := splitInline(string(b)); tests != "" {
				if have, err := os.ReadFile(dst); err == nil {
					code, _ := splitInline(string(have))
					return os.WriteFile(dst, []byte(strings.TrimRight(code, "\n")+"\n\n"+tests), 0o644)
				}
			}
		}
		return nil
	})
}

func eachFile(root string, f func(rel string) error) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		if d.IsDir() {
			if n := d.Name(); n == ".git" || n == "target" || n == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return f(filepath.ToSlash(rel))
	})
}
