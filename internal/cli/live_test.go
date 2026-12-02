package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/agy"
	"github.com/wilbeibi/catchup/internal/session"
)

const liveCmdTimeout = 90 * time.Second

var liveTagEnabled bool

type liveSetup struct {
	name, bin, token, workDir string
	roots                     session.Roots
	env, cmdArgs              []string
	unified                   bool
}

type liveProbe struct {
	name     string
	workDir  string
	roots    session.Roots
	readArgs []string
	session  string
}

// TestLiveCrossAgents runs real headless turns and cross-agent handoffs against
// installed cursor-agent, grok, and agy binaries. Run via `just cross-test` or
// `go test -tags=live -v ./internal/cli -run TestLiveCrossAgents`.
func TestLiveCrossAgents(t *testing.T) {
	if !liveTagEnabled && os.Getenv("CATCHUP_LIVE_TEST") == "" {
		t.Skip("set CATCHUP_LIVE_TEST=1, pass -tags=live, or run `just cross-test`")
	}
	ctx := context.Background()
	if deadline, ok := t.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline.Add(-15*time.Second))
		defer cancel()
	}
	home, err := os.UserHomeDir()
	if err != nil {
		t.Fatal(err)
	}
	realRoots := session.ResolveRoots(os.Getenv, home)
	want := parseLiveFilter(os.Getenv("CATCHUP_LIVE_AGENTS"))

	var setups []liveSetup
	for _, s := range []struct{ name, bin string }{{"grok", "grok"}, {"cursor", "cursor-agent"}, {"agy", "agy"}} {
		if len(want) > 0 && !slices.Contains(want, s.name) {
			continue
		}
		if _, err := exec.LookPath(s.bin); err != nil {
			t.Logf("skipping %s: %s not in PATH", s.name, s.bin)
			continue
		}
		workDir := realGitTempDir(t)
		tok := "PROBE_" + strings.ToUpper(s.name)
		prompt := "Use your file-read tool (not shell) to read /tmp/catchup-missing-probe-48123.txt. After it fails, reply on one short line mentioning port 48123 and " + tok + "."
		roots, env, cmdArgs, unified := liveAgentSetup(t, ctx, realRoots, s.name, s.bin, workDir, prompt)
		setups = append(setups, liveSetup{s.name, s.bin, tok, workDir, roots, env, cmdArgs, unified})
	}
	if len(setups) == 0 {
		t.Fatal("no requested live agents found in PATH")
	}

	var (
		mu     sync.Mutex
		probes = map[string]liveProbe{}
		wg     sync.WaitGroup
	)
	for _, st := range setups {
		wg.Add(1)
		go func(st liveSetup) {
			defer wg.Done()
			if p, ok := runLiveProducer(t, ctx, st); ok {
				mu.Lock()
				probes[st.name] = p
				mu.Unlock()
			}
		}(st)
	}
	wg.Wait()
	if t.Failed() {
		return
	}

	for _, st := range setups {
		p := probes[st.name]
		t.Run("fork/"+st.name, func(t *testing.T) {
			var got session.Source
			origFork := runFork
			defer func() { runFork = origFork }()
			runFork = func(_ context.Context, src session.Source, model string, _ io.Reader, _, _ io.Writer) error {
				got = src
				_, _, err := forkCommand(src, model)
				return err
			}
			if _, _, err := runCLI(ctx, append([]string{"fork"}, p.readArgs...), p.roots, p.workDir); err != nil {
				t.Fatal(err)
			}
			if got.Ref.Provider != st.name || got.Ref.SessionID == "" {
				t.Fatalf("fork resolved %+v", got.Ref)
			}
		})
	}

	seeds := map[[2]string]string{}
	for _, srcSpec := range setups {
		for _, dstSpec := range setups {
			if srcSpec.name == dstSpec.name {
				continue
			}
			src := probes[srcSpec.name]
			pair := [2]string{srcSpec.name, dstSpec.name}
			t.Run("into/"+srcSpec.name+"->"+dstSpec.name, func(t *testing.T) {
				var gotBin string
				var gotArgs []string
				origInto := runInto
				defer func() { runInto = origInto }()
				runInto = func(_ context.Context, name string, args []string, _ io.Reader, _, _ io.Writer) error {
					gotBin, gotArgs = name, args
					return nil
				}
				if _, _, err := runCLI(ctx, append(append([]string{"fork"}, src.readArgs...), "--into", dstSpec.name), src.roots, src.workDir); err != nil {
					t.Fatal(err)
				}
				if gotBin != dstSpec.bin || len(gotArgs) == 0 {
					t.Fatalf("into launched %q %v, want %q", gotBin, gotArgs, dstSpec.bin)
				}
				prompt := gotArgs[len(gotArgs)-1]
				if !strings.Contains(prompt, "48123") || !strings.Contains(prompt, "failure:") {
					t.Fatalf("seed prompt missing transcript or failure:\n%s", prompt)
				}
				seeds[pair] = prompt
			})
		}
	}

	type handoffJob struct {
		src   string
		setup liveSetup
	}
	var jobs []handoffJob
	for _, pair := range [][2]string{{"grok", "agy"}, {"agy", "grok"}} {
		seedPrompt, ok := seeds[pair]
		if !ok {
			continue
		}
		workDir := realGitTempDir(t)
		fullPrompt := seedPrompt + "\n\nIn one short line, what port number was chosen in the previous session?"
		roots, env, cmdArgs, unified := liveAgentSetup(t, ctx, realRoots, pair[1], pair[1], workDir, fullPrompt)
		jobs = append(jobs, handoffJob{pair[0], liveSetup{pair[1], pair[1], "", workDir, roots, env, cmdArgs, unified}})
	}
	var hwg sync.WaitGroup
	for _, j := range jobs {
		hwg.Add(1)
		go func(j handoffJob) {
			defer hwg.Done()
			verifyLiveHandoff(t, ctx, j.src, j.setup)
		}(j)
	}
	hwg.Wait()
}

func runLiveProducer(t *testing.T, ctx context.Context, st liveSetup) (liveProbe, bool) {
	if out, err := runLiveCmd(ctx, st.workDir, st.env, st.bin, st.cmdArgs...); err != nil {
		t.Errorf("%s producer failed: %v\n%s", st.name, err, out)
		return liveProbe{}, false
	}

	listProv := st.name
	if st.name == "cursor" && st.unified {
		listProv = "grok"
	}
	listJSON, _, err := runCLI(ctx, []string{listProv, "--list", "--json"}, st.roots, st.workDir)
	if err != nil {
		t.Errorf("%s list: %v", st.name, err)
		return liveProbe{}, false
	}
	var rows []struct {
		SessionID string `json:"session_id"`
	}
	if err := json.Unmarshal([]byte(listJSON), &rows); err != nil || len(rows) != 1 || rows[0].SessionID == "" {
		t.Errorf("%s list --json = %s (err=%v)", st.name, listJSON, err)
		return liveProbe{}, false
	}
	sid := rows[0].SessionID
	readArgs := []string{st.name}
	if st.name == "cursor" && st.unified {
		readArgs = []string{"cursor", "--id", sid}
	}

	agentOut, _, err := runCLI(ctx, append(slices.Clone(readArgs), "--agent"), st.roots, st.workDir)
	if err != nil {
		t.Errorf("%s --agent: %v", st.name, err)
		return liveProbe{}, false
	}
	for _, want := range []string{"48123", st.token, "failure:"} {
		if !strings.Contains(agentOut, want) {
			t.Errorf("%s --agent missing %q:\n%s", st.name, want, agentOut)
			return liveProbe{}, false
		}
	}
	toolsOut, toolsErr, err := runCLI(ctx, append(slices.Clone(readArgs), "--show", "tools"), st.roots, st.workDir)
	if err != nil || !strings.Contains(toolsOut, "catchup-missing-probe-48123") || strings.Contains(toolsErr, "no tool calls read") {
		t.Errorf("%s --show tools err=%v out=%q stderr=%q", st.name, err, toolsOut, toolsErr)
		return liveProbe{}, false
	}
	rawJSON, _, err := runCLI(ctx, append(slices.Clone(readArgs), "--json"), st.roots, st.workDir)
	if err != nil {
		t.Errorf("%s --json: %v", st.name, err)
		return liveProbe{}, false
	}
	var threadDoc struct {
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &threadDoc); err != nil {
		t.Errorf("%s --json invalid: %v", st.name, err)
		return liveProbe{}, false
	}
	for _, w := range threadDoc.Warnings {
		if strings.Contains(w, "unknown ") {
			t.Errorf("%s reported unknown format warning: %s", st.name, w)
			return liveProbe{}, false
		}
	}
	t.Logf("%s: verified session %s (unified=%v)", st.name, sid, st.unified)
	return liveProbe{name: st.name, workDir: st.workDir, roots: st.roots, readArgs: readArgs, session: sid}, true
}

func verifyLiveHandoff(t *testing.T, ctx context.Context, srcName string, dst liveSetup) {
	if out, err := runLiveCmd(ctx, dst.workDir, dst.env, dst.bin, dst.cmdArgs...); err != nil {
		t.Errorf("handoff %s->%s failed: %v\n%s", srcName, dst.name, err, out)
		return
	}
	readOut, _, err := runCLI(ctx, []string{dst.name, "--json"}, dst.roots, dst.workDir)
	if err != nil || !strings.Contains(readOut, "48123") || strings.Contains(readOut, `"unknown `) {
		t.Errorf("handoff %s->%s readback err=%v:\n%s", srcName, dst.name, err, readOut)
		return
	}
	t.Logf("handoff %s->%s: verified port recall and clean persistence", srcName, dst.name)
}

func liveAgentSetup(t *testing.T, ctx context.Context, realRoots session.Roots, name, bin, workDir, prompt string) (session.Roots, []string, []string, bool) {
	switch name {
	case "grok":
		gh := prepareGrokHome(t, realRoots.Grok)
		return session.Roots{Grok: gh}, []string{"GROK_HOME=" + gh}, []string{"--always-approve", "--disable-web-search", "-p", prompt}, true
	case "cursor":
		ver, _ := runLiveCmd(ctx, workDir, nil, bin, "--version")
		unified := strings.Contains(string(ver), "[unified]")
		curDir := realGitTempDir(t)
		if unified {
			gh := prepareGrokHome(t, realRoots.Grok)
			_ = os.WriteFile(filepath.Join(curDir, "grok-switch.json"), []byte(`{"schema":1,"provider":"cursor-cli","state":"active"}`), 0o644)
			return session.Roots{Cursor: curDir, Grok: gh}, []string{"GROK_HOME=" + gh, "CURSOR_CONFIG_DIR=" + curDir}, []string{"--always-approve", "--disable-web-search", "-p", prompt}, true
		}
		copyIfPresent(filepath.Join(realRoots.Cursor, "cli-config.json"), filepath.Join(curDir, "cli-config.json"))
		return session.Roots{Cursor: curDir}, []string{"CURSOR_CONFIG_DIR=" + curDir}, []string{"-f", "-p", prompt}, false
	default:
		t.Cleanup(func() {
			cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			sums, err := agy.New().List(cctx, realRoots, session.ListOptions{Cwd: workDir, Limit: 20})
			if err != nil || len(sums) == 0 {
				return
			}
			args := []string{"conversations", "clean", "-y"}
			for _, s := range sums {
				args = append(args, s.Ref.SessionID)
			}
			_ = exec.CommandContext(cctx, "agy", args...).Run()
		})
		return session.Roots{Agy: realRoots.Agy}, nil, []string{"--dangerously-skip-permissions", "-p", prompt}, false
	}
}

func runLiveCmd(ctx context.Context, dir string, env []string, bin string, args ...string) ([]byte, error) {
	cctx, cancel := context.WithTimeout(ctx, liveCmdTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), env...)
	return cmd.CombinedOutput()
}

func prepareGrokHome(t *testing.T, srcHome string) string {
	t.Helper()
	gh := realGitTempDir(t)
	copyIfPresent(filepath.Join(srcHome, "auth.json"), filepath.Join(gh, "auth.json"))
	linkIfPresent(filepath.Join(srcHome, "runtime"), filepath.Join(gh, "runtime"))
	t.Cleanup(func() {
		cctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(cctx, "grok", "leader", "kill")
		cmd.Env = append(os.Environ(), "GROK_HOME="+gh)
		_ = cmd.Run()
	})
	return gh
}

func copyIfPresent(src, dst string) {
	if raw, err := os.ReadFile(src); err == nil {
		_ = os.WriteFile(dst, raw, 0o600)
	}
}

func linkIfPresent(src, dst string) {
	if _, err := os.Stat(src); err == nil {
		_ = os.Symlink(src, dst)
	}
}

func realGitTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("git", "init", "-q")
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	return dir
}

func runCLI(ctx context.Context, args []string, roots session.Roots, cwd string) (string, string, error) {
	var out, errBuf bytes.Buffer
	err := Run(ctx, args, roots, nil, nil, nil, "live-test", cwd, strings.NewReader(""), &out, &errBuf)
	return out.String(), errBuf.String(), err
}

func parseLiveFilter(raw string) []string {
	var out []string
	for _, f := range strings.Split(raw, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}
