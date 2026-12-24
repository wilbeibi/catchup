package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Ask is one agent run: a prompt given to one model inside one workspace.
type Ask struct {
	Model    string
	Effort   string
	Prompt   string
	Dir      string
	Schema   string // JSON schema for a structured answer, or ""
	ReadOnly bool
	NoTools  bool
	Budget   float64
	Timeout  time.Duration
}

// Reply is what came back, with what it cost at list price.
type Reply struct {
	Model   string          `json:"model"`
	Text    string          `json:"text"`
	Data    json.RawMessage `json:"data,omitempty"`
	Cost    float64         `json:"cost"`
	Turns   int             `json:"turns"`
	Seconds float64         `json:"seconds"`
	Stop    string          `json:"stop,omitempty"` // why it ended, when not normally
	Models  []string        `json:"models"`
}

// hidden lists directories an isolated agent must not be able to read: the
// job store with the real answers, the person's repositories and transcripts.
func hidden() []string {
	home, _ := os.UserHomeDir()
	dirs := []string{home + "/.claude/projects", home + "/.claude/file-history", home + "/.codex/sessions", storeDir()}
	return append(dirs, filepath.SplitList(os.Getenv("DOWNSHIFT_HIDE"))...)
}

// isolate wraps argv so the process sees only its own workspace, at /job, and
// empty directories in place of every hidden one, other workspaces included.
// Needed only when replaying past jobs, whose answers exist.
func isolate(dir string, argv []string) []string {
	w := workDir()
	script := "mkdir -p /job\nmount --make-rprivate /\nmount --bind \"$0\" /job\n" +
		fmt.Sprintf("keep=$(mktemp -d /run/ds-XXXX); cp %[1]q/shell.sh %[1]q/gitconfig $keep/\nmount -t tmpfs tmpfs %[1]q; mv $keep/* %[1]q/; rmdir $keep\n", w)
	for _, d := range hidden() {
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			script += fmt.Sprintf("mount -t tmpfs tmpfs %q\n", d)
		}
	}
	script += "cd /job && exec \"$@\""
	return append([]string{"unshare", "-m", "bash", "-ec", script, dir}, argv...)
}

// loopback turns 127.0.0.1 back on inside an empty network namespace: many
// tests start a local server, and must still work with the outside cut off.
const loopback = `ip link set lo up 2>/dev/null || python3 -c 'import fcntl,socket,struct; fcntl.ioctl(socket.socket(), 0x8914, struct.pack("16sH", b"lo", 0x49))'; `

// offline runs a shell command with no network and a clean environment.
func offline(ctx context.Context, dir, command string) *exec.Cmd {
	args := []string{"env", "-i", "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"),
		"GOPROXY=off", "GOFLAGS=-mod=mod", "CARGO_NET_OFFLINE=true", "CARGO_INCREMENTAL=0", "CARGO_PROFILE_DEV_DEBUG=0", "TERM=dumb", "GIT_CONFIG_GLOBAL=" + gitConfig(), "GOCACHE=" + filepath.Join(workDir(), "gocache"),
		"bash", "-c", command}
	if canIsolate() {
		args = append([]string{"unshare", "-n", "bash", "-c", loopback + `exec "$@"`, "-"}, args...)
	}
	c := exec.CommandContext(ctx, args[0], args[1:]...)
	c.Dir = dir
	killTree(c)
	return c
}

func canIsolate() bool {
	return exec.Command("unshare", "-n", "-m", "true").Run() == nil
}

func (a Ask) Run(isolated bool) (Reply, error) {
	if a.Timeout == 0 {
		a.Timeout = 25 * time.Minute
	}
	tools := "Bash,Read,Edit,Write,Grep,Glob"
	if a.ReadOnly {
		tools = "Read,Grep,Glob"
	}
	argv := []string{"claude", "-p", "--model", a.Model, "--permission-mode", "dontAsk", "--strict-mcp-config",
		"--setting-sources", "", "--no-session-persistence", "--output-format", "json"}
	if a.NoTools {
		argv = append(argv, "--tools", "")
	} else {
		argv = append(argv, "--tools", tools, "--allowedTools", tools)
	}
	if a.Effort != "" {
		argv = append(argv, "--effort", a.Effort)
	}
	if strings.Contains(a.Model, "haiku") {
		argv = append(argv, "--autocompact", "100000") // Haiku costs 5x above 100k tokens of input
	}
	if a.Budget > 0 {
		argv = append(argv, "--max-budget-usd", fmt.Sprint(a.Budget))
	}
	if a.Schema != "" {
		argv = append(argv, "--json-schema", a.Schema)
	}
	ctx, cancel := context.WithTimeout(context.Background(), a.Timeout)
	defer cancel()
	env := os.Environ()
	if isolated {
		w, err := shellWrapper()
		if err != nil {
			return Reply{}, err
		}
		env = append(env, "CLAUDE_CODE_SHELL_PREFIX="+w)
		argv = isolate(a.Dir, argv)
	}
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.Dir = a.Dir
	c.Stdin = strings.NewReader(a.Prompt)
	c.Env = env
	killTree(c)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	start := time.Now()
	runErr := c.Run()
	r := Reply{Model: a.Model, Seconds: time.Since(start).Seconds()}
	var raw struct {
		Result     string                     `json:"result"`
		Structured json.RawMessage            `json:"structured_output"`
		Cost       float64                    `json:"total_cost_usd"`
		Turns      int                        `json:"num_turns"`
		Subtype    string                     `json:"subtype"`
		IsError    bool                       `json:"is_error"`
		ModelUsage map[string]json.RawMessage `json:"modelUsage"`
	}
	if err := json.Unmarshal(out.Bytes(), &raw); err != nil {
		if ctx.Err() != nil {
			// The cost of a killed run is unknown; record the budget, never zero.
			r.Stop, r.Cost = "timeout", a.Budget
			return r, nil
		}
		return r, fmt.Errorf("agent gave no result: %v: %s", runErr, tail(errb.String()+out.String(), 600))
	}
	r.Text, r.Data, r.Cost, r.Turns = raw.Result, raw.Structured, raw.Cost, raw.Turns
	for m := range raw.ModelUsage {
		r.Models = append(r.Models, m)
	}
	if raw.Subtype != "success" {
		r.Stop = raw.Subtype
	} else if raw.IsError {
		return r, errors.New("agent error: " + tail(raw.Result, 400))
	}
	return r, nil
}

// shellWrapper writes the script every isolated agent command runs through.
func shellWrapper() (string, error) {
	p := filepath.Join(workDir(), "shell.sh")
	body := `#!/bin/bash
exec unshare -n bash -c '` + strings.ReplaceAll(loopback, "'", `'\''`) + `exec "$@"' - env -i PATH="$PATH" HOME="$HOME" GOPROXY=off GOFLAGS=-mod=mod CARGO_NET_OFFLINE=true CARGO_INCREMENTAL=0 CARGO_PROFILE_DEV_DEBUG=0 TERM=dumb GIT_CONFIG_GLOBAL=` + gitConfig() + ` bash -c "$*"
`
	if b, err := os.ReadFile(p); err == nil && string(b) == body {
		return p, nil
	}
	tmp := fmt.Sprintf("%s.%d", p, time.Now().UnixNano())
	if err := os.WriteFile(tmp, []byte(body), 0o755); err != nil {
		return "", err
	}
	return p, os.Rename(tmp, p)
}

func tail(s string, n int) string {
	if len(s) > n {
		return "…" + s[len(s)-n:]
	}
	return s
}

// gitConfig is a neutral git identity: signing or hooks in the person's own
// configuration must not decide whether a test passes.
func gitConfig() string {
	p := filepath.Join(workDir(), "gitconfig")
	if _, err := os.Stat(p); err != nil {
		os.WriteFile(p, []byte("[user]\n\tname = dev\n\temail = dev@localhost\n[init]\n\tdefaultBranch = main\n"), 0o644)
	}
	return p
}
