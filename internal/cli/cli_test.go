package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

// fixtureRoot is a real directory that every fixture path hangs under. Two
// things need that: the stores record an absolute cwd and --dir resolves
// through filepath.Abs, so a bare Unix literal matches nothing on Windows;
// and a Windows fork --into writes its seed into the directory the agent
// starts in, which therefore has to be somewhere a test may write. Forward
// slashes throughout — they need no JSON escaping, and filepath.Clean
// normalizes them inside session.SameDir.
var fixtureRoot = func() string {
	dir, err := os.MkdirTemp("", "catchup-cli")
	if err != nil {
		panic(err)
	}
	return filepath.ToSlash(dir)
}()

func TestMain(m *testing.M) {
	code := m.Run()
	os.RemoveAll(fixtureRoot)
	os.Exit(code)
}

// fxDir renders one fixture directory under that root.
func fxDir(p string) string { return fixtureRoot + p }

// fxBody does the same for every directory quoted inside a fixture body.
func fxBody(s string) string {
	return strings.ReplaceAll(s, `"/home/u`, `"`+fixtureRoot+`/home/u`)
}

// seedText is what the launched agent effectively receives. On Windows the
// transcript travels in a file beside it rather than in argv, so assertions
// about what was handed over read both through here and stay channel-blind;
// TestSeedPromptChannel covers the channel itself.
func seedText(t *testing.T, dir, prompt string) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return prompt
	}
	rel := seedPathRE.FindString(prompt)
	if rel == "" {
		t.Fatalf("prompt names no seed file, so the transcript went nowhere: %q", prompt)
	}
	b, err := os.ReadFile(filepath.Join(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return prompt + "\n\n" + string(b)
}

// seedPathRE picks the seed file out of a prompt that points at one. Reading
// the named path, rather than globbing the directory, keeps a test that seeds
// twice from seeing the first seed in the second assertion.
var seedPathRE = regexp.MustCompile(regexp.QuoteMeta(seedDirName) + `[\\/]seed-[-0-9a-z]+\.md`)

const rollout = `{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":"sess-1","cwd":"/home/u/src/proj","cli_version":"0.1"}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello from cli test"}]}}
{"timestamp":"2026-06-26T21:32:00.0Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"timeout_ms\": 120000, \"cmd\": \"rg -n zanzibar\"}","call_id":"call-1"}}
{"timestamp":"2026-06-26T21:32:08.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi back"}]}}
`

// codexRoot writes a single codex rollout fixture and returns a Roots pointing at
// it, exercising the real codex provider through cli.Run.
func codexRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-sess-1.jsonl"), []byte(fxBody(rollout)), 0o644); err != nil {
		t.Fatal(err)
	}
	return session.Roots{Codex: root}
}

func run(t *testing.T, roots session.Roots, args ...string) string {
	t.Helper()
	return runWithCwd(t, roots, "", args...)
}

// claudeRoot writes two Claude transcripts sharing one working directory and
// returns a Roots pointing at them. sess-new is given the newer mtime, so
// "newest in cwd" resolves to it; a test can then prove that an injected
// current-session id (sess-old) wins over recency.
func claudeRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(id, text string, mod time.Time) {
		lines := fmt.Sprintf(
			`{"type":"user","sessionId":%q,"cwd":"/home/u/proj","timestamp":"2026-06-26T10:00:00Z","message":{"role":"user","content":%q}}
{"type":"assistant","sessionId":%q,"cwd":"/home/u/proj","timestamp":"2026-06-26T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"rg -n zanzibar"}}]}}
`, id, text, id)
		p := filepath.Join(dir, id+".jsonl")
		if err := os.WriteFile(p, []byte(fxBody(lines)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	write("sess-old", "old session question", now.Add(-time.Hour))
	write("sess-new", "new session question", now)
	return session.Roots{Claude: root}
}

func piAgentRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "--home-u-src-proj--")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"type":"session","version":3,"id":"pi-1","timestamp":"2026-06-28T02:50:19.365Z","cwd":"/home/u/src/proj"}
{"type":"message","id":"m1","parentId":null,"timestamp":"2026-06-28T02:50:23.414Z","message":{"role":"user","content":[{"type":"text","text":"hello pi"}]}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-06-28T02:50:26.242Z","message":{"role":"assistant","content":[{"type":"text","text":"hi pi"}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "2026-06-28T02-50-19-365Z_pi-1.jsonl"), []byte(fxBody(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return session.Roots{PiAgent: root}
}

// grokRoot writes one Grok session under a percent-encoded cwd group and
// returns a Roots pointing at it. summary.json is the index entry; the
// transcript is updates.jsonl.
func grokRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "%2Fhome%2Fu%2Fsrc%2Fproj", "gr-1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	summary := `{"info":{"id":"gr-1","cwd":"/home/u/src/proj"},"generated_title":"grok session","last_active_at":"2026-07-18T15:20:00Z"}`
	updates, err := os.ReadFile("../grok/testdata/updates.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "summary.json"), []byte(summary), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "updates.jsonl"), updates, 0o644); err != nil {
		t.Fatal(err)
	}
	return session.Roots{Grok: root}
}

func runWithCwd(t *testing.T, roots session.Roots, cwd string, args ...string) string {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), args, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut); err != nil {
		t.Fatalf("Run(%v) error: %v (stderr: %s)", args, err, errOut.String())
	}
	return out.String()
}

// fakeProvider serves a fixed newest-first listing so resolveRank's
// composition can be tested without fixtures.
type fakeProvider struct{ ids []string }

func (f fakeProvider) Resolve(ctx context.Context, roots session.Roots, id string) (session.Source, error) {
	for _, x := range f.ids {
		if x == id {
			return session.Source{Ref: session.Ref{Provider: "fake", SessionID: id}}, nil
		}
	}
	return session.Source{}, fmt.Errorf("fake: no session with id %q", id)
}

func (f fakeProvider) Read(ctx context.Context, src session.Source) (session.Thread, error) {
	return session.Thread{Source: src}, nil
}

func (f fakeProvider) List(ctx context.Context, roots session.Roots, opts session.ListOptions) ([]session.Summary, error) {
	var out []session.Summary
	for i, id := range f.ids {
		if len(out) >= opts.EffectiveLimit() {
			break
		}
		out = append(out, session.Summary{Ref: session.Ref{Provider: "fake", SessionID: id}, Rank: i + 1})
	}
	return out, nil
}

func TestResolveRank(t *testing.T) {
	ctx := context.Background()
	prov := fakeProvider{ids: []string{"newest", "middle", "oldest"}}

	src, err := resolveRank(ctx, prov, "fake", session.Roots{}, session.ListOptions{}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if src.Ref.SessionID != "middle" {
		t.Errorf("rank 2 = %s, want middle", src.Ref.SessionID)
	}
	if _, err := resolveRank(ctx, prov, "fake", session.Roots{}, session.ListOptions{}, 9); err == nil || !strings.Contains(err.Error(), "out of range") {
		t.Errorf("want out-of-range error, got %v", err)
	}
	if _, err := resolveRank(ctx, prov, "fake", session.Roots{}, session.ListOptions{}, 0); err == nil || !strings.Contains(err.Error(), "rank must be >= 1") {
		t.Errorf("want rank-must-be-positive error, got %v", err)
	}
}

// A directory with no sessions must produce a next step, not a dead end: the
// error names the directory that has the provider's newest session.
func TestEmptyStateHint(t *testing.T) {
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"codex"}, codexRoot(t), nil, nil, nil, "test", fxDir("/somewhere/else"), nil, &out, &errOut)
	if err == nil {
		t.Fatal("want error when cwd has no sessions")
	}
	for _, want := range []string{"no sessions in " + fxDir("/somewhere/else"), "newest is in " + fxDir("/home/u/src/proj")} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q missing %q", err, want)
		}
	}
}

func TestListJSON(t *testing.T) {
	out := runWithCwd(t, codexRoot(t), fxDir("/home/u/src/proj"), "codex", "--list", "--json")
	var rows []map[string]any
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		t.Fatalf("listing is not JSON: %v\n%s", err, out)
	}
	if len(rows) != 1 {
		t.Fatalf("got %d rows, want 1: %+v", len(rows), rows)
	}
	r := rows[0]
	if r["session_id"] != "sess-1" || r["agent"] != "codex" || r["rank"] != float64(1) || r["cwd"] != fxDir("/home/u/src/proj") {
		t.Errorf("row = %+v", r)
	}
}

func TestEmptyCrossAgentJSONListing(t *testing.T) {
	roots := session.ResolveRoots(func(string) string { return "" }, t.TempDir())
	cwd := t.TempDir()
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"--list", "--json"}, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut)
	if err != nil {
		t.Fatal(err)
	}
	if out.String() != "[]\n" {
		t.Errorf("stdout = %q, want []", out.String())
	}
	if !strings.Contains(errOut.String(), "no sessions") {
		t.Errorf("missing diagnosis on stderr: %q", errOut.String())
	}
	if strings.Contains(errOut.String(), "opencode sessions omitted") || strings.Contains(errOut.String(), "zcode sessions omitted") {
		t.Errorf("absent database warned: %q", errOut.String())
	}
	for _, db := range []string{filepath.Join(roots.OpenCode, "opencode.db"), filepath.Join(roots.ZCode, "db.sqlite")} {
		if err := os.MkdirAll(filepath.Dir(db), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(db, []byte("not sqlite"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	out.Reset()
	errOut.Reset()
	if err := Run(context.Background(), []string{"--list", "--json"}, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"opencode", "zcode"} {
		if !strings.Contains(errOut.String(), name+" sessions omitted") {
			t.Errorf("corrupt %s database was silent: %s", name, errOut.String())
		}
	}
}

func TestListHTMLRejected(t *testing.T) {
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"codex", "--list", "--html"}, codexRoot(t), nil, nil, nil, "test", "", nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "--html does not apply to listings") {
		t.Errorf("want listing-format rejection, got %v", err)
	}
}

func TestRunCwdFiltering(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}

	catchupRollout := `{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":"sess-catchup","cwd":"/home/u/src/catchup","cli_version":"0.1"}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"refactor the auth module"}]}}
{"timestamp":"2026-06-26T21:32:08.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"done"}]}}
`
	otherRollout := `{"timestamp":"2026-06-26T22:00:00.0Z","type":"session_meta","payload":{"id":"sess-other","cwd":"/home/u/src/other","cli_version":"0.1"}}
{"timestamp":"2026-06-26T22:01:00.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"unrelated work"}]}}
{"timestamp":"2026-06-26T22:02:00.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "rollout-sess-catchup.jsonl"), []byte(fxBody(catchupRollout)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rollout-sess-other.jsonl"), []byte(fxBody(otherRollout)), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := session.Roots{Codex: root}

	// With cwd: only the matching session appears. Asserted against --json,
	// which is where session ids live; the table shows handles and titles.
	out := runWithCwd(t, roots, fxDir("/home/u/src/catchup"), "codex", "--list", "--json")
	if !strings.Contains(out, "sess-catchup") {
		t.Errorf("expected sess-catchup in cwd-filtered listing, got:\n%s", out)
	}
	if strings.Contains(out, "sess-other") {
		t.Errorf("unexpected sess-other in cwd-filtered listing, got:\n%s", out)
	}

	// --dir substitutes another directory for the cwd.
	out = runWithCwd(t, roots, fxDir("/somewhere/else"), "codex", "--list", "--json", "--dir", fxDir("/home/u/src/other"))
	if !strings.Contains(out, "sess-other") || strings.Contains(out, "sess-catchup") {
		t.Errorf("--dir should select exactly the named directory, got:\n%s", out)
	}
}

// Agents record the resolved directory while the shell reports the link it
// was entered by, so both spellings have to find the session.
func TestRunFindsSessionsThroughALink(t *testing.T) {
	t.Run("symlink", func(t *testing.T) { testRunThroughLink(t, os.Symlink) })
	if runtime.GOOS == "windows" {
		t.Run("junction", func(t *testing.T) {
			testRunThroughLink(t, func(target, link string) error {
				return exec.Command("cmd", "/c", "mklink", "/J", link, target).Run()
			})
		})
	}
}

func testRunThroughLink(t *testing.T, makeLink func(target, link string) error) {
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// The project sits below the link, as a repo does in a linked source tree.
	real, link := filepath.Join(home, "real", "proj"), filepath.Join(home, "link", "proj")
	if err := os.MkdirAll(real, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := makeLink(filepath.Dir(real), filepath.Dir(link)); err != nil {
		t.Skipf("link unavailable: %v", err)
	}
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for id, cwd := range map[string]string{"sess-real": real, "sess-link": link} {
		recorded, err := json.Marshal(cwd)
		if err != nil {
			t.Fatal(err)
		}
		body := `{"type":"user","sessionId":"` + id + `","cwd":` + string(recorded) + `,"timestamp":"2026-06-26T10:00:00Z","message":{"role":"user","content":"hi"}}`
		if err := os.WriteFile(filepath.Join(dir, id+".jsonl"), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// The resolved spelling is the newest, so a single read has to pick it.
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "sess-link.jsonl"), old, old); err != nil {
		t.Fatal(err)
	}
	roots := session.Roots{Claude: root}
	for _, args := range [][]string{{"claude", "--list", "--json"}, {"--list", "--json"}, {"claude", "--list", "--json", "-q", "hi"}} {
		out := runWithCwd(t, roots, link, args...)
		if !strings.Contains(out, "sess-real") || !strings.Contains(out, "sess-link") {
			t.Errorf("%v inside the link should list both spellings, got:\n%s", args, out)
		}
	}
	for _, args := range [][]string{{"claude/1", "--json"}, {"--json"}} {
		if out := runWithCwd(t, roots, link, args...); !strings.Contains(out, "sess-real") {
			t.Errorf("%v inside the link should read sess-real, got:\n%s", args, out)
		}
	}
}

// A session that cd'd away mid-conversation stays selectable where it began,
// end to end: the listing, the bare read that picks the newest agent in the
// directory, and the fork source all follow the opening directory.
func TestRunFindsAMovedSessionWhereItStarted(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := fxBody(`{"type":"user","sessionId":"sess-moved","cwd":"/home/u/src/proj","timestamp":"2026-06-26T10:00:00Z","message":{"role":"user","content":"start in the repo root"}}
{"type":"assistant","sessionId":"sess-moved","cwd":"/home/u/src/proj/internal","timestamp":"2026-06-26T10:01:00Z","message":{"role":"assistant","content":[{"type":"text","text":"moved into the subdirectory"}]}}
`)
	if err := os.WriteFile(filepath.Join(dir, "sess-moved.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := session.Roots{Claude: root}

	out := runWithCwd(t, roots, fxDir("/home/u/src/proj"), "claude", "--list", "--json")
	if !strings.Contains(out, "sess-moved") {
		t.Errorf("listing where the session started should find it, got:\n%s", out)
	}
	out = runWithCwd(t, roots, fxDir("/home/u/src/proj/internal"), "claude", "--list", "--json")
	if strings.Contains(out, "sess-moved") {
		t.Errorf("listing where the session only wandered should not find it, got:\n%s", out)
	}

	// The bare read names no agent, so it goes through newestAcross.
	out = runWithCwd(t, roots, fxDir("/home/u/src/proj"), "--json")
	if !strings.Contains(out, "sess-moved") {
		t.Errorf("bare read in the opening directory got:\n%s", out)
	}

	var got session.Source
	withForkRunner(t, func(ctx context.Context, src session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
		got = src
		return nil
	})
	var buf, errOut bytes.Buffer
	args := []string{"fork", "claude"}
	if err := Run(context.Background(), args, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &buf, &errOut); err != nil {
		t.Fatalf("Run(%v) error: %v (stderr: %s)", args, err, errOut.String())
	}
	if got.Ref.SessionID != "sess-moved" {
		t.Errorf("fork dispatched %+v, want sess-moved", got.Ref)
	}
}

// The worktree recipe: from a fresh directory, --dir points the fork source
// back at the directory where the sessions actually live.
func TestRunForkFromAnotherDir(t *testing.T) {
	roots := codexPairRoot(t) // sessions live in /home/u/src/proj
	var got session.Source
	withForkRunner(t, func(ctx context.Context, src session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
		got = src
		return nil
	})
	var out, errOut bytes.Buffer
	args := []string{"fork", "codex", "--dir", fxDir("/home/u/src/proj")}
	if err := Run(context.Background(), args, roots, nil, nil, nil, "test", fxDir("/somewhere/worktree"), nil, &out, &errOut); err != nil {
		t.Fatalf("Run(%v) error: %v (stderr: %s)", args, err, errOut.String())
	}
	if got.Ref.SessionID != "sess-parser" {
		t.Fatalf("fork --dir dispatched %+v, want newest in named dir (sess-parser)", got.Ref)
	}
}

// A seed names both directories when the agent starts somewhere other than where
// the session ran, and only then. The percent sign guards the Windows seed,
// whose lead is a format string.
func TestRunForkIntoNamesDirs(t *testing.T) {
	roots := codexPairRoot(t) // sessions live in /home/u/src/proj
	source, worktree := fxDir("/home/u/src/proj"), filepath.Join(t.TempDir(), "100%done")
	if err := os.Mkdir(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	moved := fmt.Sprintf("It ran in %s; you are now in %s, so work there.", source, worktree)
	for launch, want := range map[string]bool{source: false, worktree: true} {
		var prompt string
		withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			prompt = args[len(args)-1]
			return nil
		})
		var out, errOut bytes.Buffer
		args := []string{"fork", "codex", "--dir", source, "--into", "claude"}
		if err := Run(context.Background(), args, roots, nil, nil, nil, "test", launch, nil, &out, &errOut); err != nil {
			t.Fatalf("Run(%v) from %s: %v (stderr: %s)", args, launch, err, errOut.String())
		}
		if got := strings.Contains(prompt, moved); got != want {
			t.Errorf("seed launched in %s names both directories = %v, want %v:\n%.300s", launch, got, want, prompt)
		}
		if got := strings.Contains(prompt, "session in this directory."); got == want {
			t.Errorf("seed launched in %s says the session ran there = %v, want %v", launch, got, !want)
		}
	}
}

// setHome points os.UserHomeDir at dir. The variable it reads is
// platform-specific, so tests that stand in a home go through here rather
// than setting $HOME and passing only on Unix.
func setHome(t *testing.T, dir string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", dir)
		return
	}
	t.Setenv("HOME", dir)
}

func TestExpandTilde(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	abs := filepath.Join(home, "abs", "path")
	tests := []struct{ in, want string }{
		{"~", home},
		{"~/proj", filepath.Join(home, "proj")},
		{abs, abs},
		{"~user/x", "~user/x"}, // other users' homes are not resolved
	}
	if runtime.GOOS == "windows" {
		// cmd.exe expands neither spelling, so both arrive intact.
		tests = append(tests, struct{ in, want string }{`~\proj`, filepath.Join(home, "proj")})
	}
	for _, tt := range tests {
		if got := expandTilde(tt.in); got != tt.want {
			t.Errorf("expandTilde(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestRunRendersLatestMarkdown(t *testing.T) {
	out := run(t, codexRoot(t), "codex")
	for _, want := range []string{"agent: codex", "session: sess-1", "## 1. user", "hello from cli test", "## 2. assistant", "hi back"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestRunRendersPiAgentMarkdown(t *testing.T) {
	out := run(t, piAgentRoot(t), "pi-agent")
	for _, want := range []string{"agent: pi-agent", "session: pi-1", "## 1. user", "hello pi", "## 2. assistant", "hi pi"} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
}

func TestLastTurns(t *testing.T) {
	// Keeping the last turn must start at the final user message and include
	// every assistant reply that follows it — not the prior exchange or the
	// compaction marker before it.
	u := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: s}
	}
	a := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: s}
	}
	compact := session.Entry{Kind: session.KindCompact}
	failed := session.Failure("Bash", json.RawMessage(`{"command":"go test ./..."}`), "FAIL", time.Time{})

	remark := u("remark")
	remark.MidTurn = true

	// A failure is the world answering inside a turn, and a remark is the user
	// speaking inside one: neither starts a turn.
	thread := session.Thread{Entries: []session.Entry{
		u("q1"), a("a1"),
		compact,
		u("q2"), failed, a("a2a"), remark, a("a2b"),
	}}

	got := lastTurns(thread, 1)
	want := []string{"q2", "FAIL", "a2a", "remark", "a2b"}
	if len(got.Entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(got.Entries), len(want))
	}
	for i, e := range got.Entries {
		if e.Text != want[i] {
			t.Errorf("entry %d = %q, want %q", i, e.Text, want[i])
		}
	}
	if got := lastTurns(thread, 2); len(got.Entries) != len(thread.Entries) {
		t.Errorf("--last 2 kept %d entries, want all %d", len(got.Entries), len(thread.Entries))
	}

	// A fork seed puts back the opening request the trim cut off, and only then.
	got, opened := withOpening(thread, lastTurns(thread, 1))
	if want := []string{"q1", "q2", "FAIL", "a2a", "remark", "a2b"}; !opened || len(got.Entries) != len(want) || got.Entries[0].Text != "q1" {
		t.Errorf("withOpening(--last 1) = %d entries starting %q (opened %v), want %v", len(got.Entries), got.Entries[0].Text, opened, want)
	}
	if got, opened := withOpening(thread, lastTurns(thread, 2)); opened || len(got.Entries) != len(thread.Entries) {
		t.Errorf("withOpening(--last 2) = %d entries (opened %v), want the untrimmed thread unchanged", len(got.Entries), opened)
	}
}

// TestClampEntriesBoundsFailures covers the two fields a failure carries: a
// dumped output takes the generated ceiling, an oversized input the pasted
// one, and the entry keeps its kind and tool either way.
func TestClampEntriesBoundsFailures(t *testing.T) {
	input := `{"file_path":"/tmp/big.txt","content":"` + strings.Repeat("x", 10000) + `"}`
	output := strings.Repeat("GET /health 200\n", 4000)
	thread := session.Thread{Entries: []session.Entry{
		{Kind: session.KindMessage, Role: session.RoleUser, Text: "write the file"},
		session.Failure("Write", json.RawMessage(input), output, time.Time{}),
	}}

	got := clampEntries(thread, "")
	if got.Entries[0] != thread.Entries[0] {
		t.Errorf("message entry changed: %+v", got.Entries[0])
	}
	f := got.Entries[1]
	if f.Kind != session.KindFailure || f.Tool != "Write" {
		t.Errorf("failure lost its shape: %+v", f)
	}
	inputText := f.InputText()
	if len(inputText) > clampPastedMaxBytes || !strings.Contains(inputText, "elided") {
		t.Errorf("input not clamped: %d bytes", len(inputText))
	}
	if !strings.HasPrefix(inputText, `{"file_path":"/tmp/big.txt"`) {
		t.Errorf("input lost its head: %.80s", inputText)
	}
	if len(f.Text) > clampGeneratedMaxBytes || !strings.Contains(f.Text, "elided") {
		t.Errorf("output not clamped: %d bytes", len(f.Text))
	}
	if thread.Entries[1].Input != input || thread.Entries[1].Text != output {
		t.Error("clampEntries mutated the caller's thread")
	}
}

func TestSinceCompact(t *testing.T) {
	u := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: s}
	}
	a := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: s}
	}
	summary := session.Entry{Kind: session.KindCompact, Text: "recap so far"}

	// Keep the last compaction entry (the recap) and everything after it.
	thread := session.Thread{Entries: []session.Entry{
		u("q1"), a("a1"),
		summary,
		u("q2"), a("a2"),
	}}
	got := sinceCompact(thread)
	want := []string{"recap so far", "q2", "a2"}
	if len(got.Entries) != len(want) {
		t.Fatalf("got %d entries, want %d", len(got.Entries), len(want))
	}
	for i, e := range got.Entries {
		if e.Text != want[i] {
			t.Errorf("entry %d = %q, want %q", i, e.Text, want[i])
		}
	}
	if len(got.Warnings) != 0 {
		t.Errorf("marker with summary: unexpected warnings %q", got.Warnings)
	}

	// Entries the log marks Retained survived the compaction verbatim, so they
	// belong to what the agent resumed with even though they sit before the
	// marker. Everything else before it does not.
	kept := u("q1")
	kept.Retained = true
	carried := session.Thread{Entries: []session.Entry{
		kept, a("a1"), u("dropped"),
		{Kind: session.KindCompact},
		u("q2"),
	}}
	got = sinceCompact(carried)
	want = []string{"q1", "", "q2"}
	if len(got.Entries) != len(want) {
		t.Fatalf("retained: got %d entries, want %d: %+v", len(got.Entries), len(want), got.Entries)
	}
	for i, e := range got.Entries {
		if e.Text != want[i] {
			t.Errorf("retained entry %d = %q, want %q", i, e.Text, want[i])
		}
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "no readable summary") {
		t.Errorf("retained: warnings = %q, want the provider-neutral summary warning", got.Warnings)
	}

	// A marker with no summary text still cuts, but says how to include earlier turns.
	bare := session.Thread{Entries: []session.Entry{
		u("q1"), a("a1"),
		{Kind: session.KindCompact},
		u("q2"), a("a2"),
	}}
	got = sinceCompact(bare)
	if len(got.Entries) != 3 {
		t.Fatalf("bare marker: got %d entries, want 3", len(got.Entries))
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "--last N") {
		t.Errorf("bare marker: warnings = %q, want one mentioning --last N", got.Warnings)
	}

	// No compaction marker: the whole thread is returned unchanged.
	plain := session.Thread{Entries: []session.Entry{u("q1"), a("a1")}}
	if got := sinceCompact(plain); len(got.Entries) != 2 {
		t.Errorf("no-compaction: got %d entries, want 2", len(got.Entries))
	}
}

func TestCurrentSessionBeatsNewest(t *testing.T) {
	roots := claudeRoot(t)
	cwd := fxDir("/home/u/proj")

	// With no injected current id, the default selection is the newest session
	// in cwd.
	out := runWithCwd(t, roots, cwd, "claude")
	if !strings.Contains(out, "session: sess-new") {
		t.Fatalf("default should resolve newest-in-cwd, got:\n%s", out)
	}

	// Claude injects the live session's id; it must win over recency so the
	// right one of several sessions sharing a directory is picked.
	var got, errOut bytes.Buffer
	current := map[string]string{session.ProviderClaude: "sess-old"}
	if err := Run(context.Background(), []string{"claude"}, roots, current, nil, nil, "test", cwd, nil, &got, &errOut); err != nil {
		t.Fatalf("Run error: %v (stderr: %s)", err, errOut.String())
	}
	if !strings.Contains(got.String(), "session: sess-old") {
		t.Errorf("injected current id should win over newest, got:\n%s", got.String())
	}
	if strings.Contains(got.String(), "sess-new") {
		t.Errorf("newest session leaked despite injected current id:\n%s", got.String())
	}

	// A session the agent never saved has an id and no log: newest-in-cwd again.
	var unsaved bytes.Buffer
	if err := Run(context.Background(), []string{"claude"}, roots, map[string]string{session.ProviderClaude: "sess-unsaved"}, nil, nil, "test", cwd, nil, &unsaved, &errOut); err != nil {
		t.Fatalf("Run with an unsaved current session: %v (stderr: %s)", err, errOut.String())
	}
	if !strings.Contains(unsaved.String(), "session: sess-new") {
		t.Errorf("unsaved current session should fall back to newest, got:\n%s", unsaved.String())
	}

	// An explicit --dir outranks the injected current id: pointing at a
	// directory means pointing away from the session this process sits in.
	var dirOut bytes.Buffer
	if err := Run(context.Background(), []string{"claude", "--dir", fxDir("/home/u/proj")}, roots, current, nil, nil, "test", cwd, nil, &dirOut, &errOut); err != nil {
		t.Fatalf("Run --dir error: %v (stderr: %s)", err, errOut.String())
	}
	if !strings.Contains(dirOut.String(), "session: sess-new") {
		t.Errorf("--dir should fall back to newest-in-dir, not the injected current id, got:\n%s", dirOut.String())
	}
}

func TestRunUnknownProvider(t *testing.T) {
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"bogus"}, session.Roots{}, nil, nil, nil, "test", "", nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Errorf("expected unknown agent error, got %v", err)
	}
}

func TestRunForkProvider(t *testing.T) {
	roots := codexRoot(t)
	var got session.Source
	withForkRunner(t, func(ctx context.Context, src session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
		got = src
		return nil
	})

	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"fork", "codex"}, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &out, &errOut); err != nil {
		t.Fatalf("Run fork error: %v (stderr: %s)", err, errOut.String())
	}
	if got.Ref.Provider != session.ProviderCodex || got.Ref.SessionID != "sess-1" {
		t.Fatalf("fork dispatched %+v, want codex sess-1", got.Ref)
	}
}

// multiProviderRoots writes an older codex session and a newer pi-agent
// session sharing one working directory, so "newest across providers" must
// pick pi-agent. Used by both the bare fork and the bare read tests.
func multiProviderRoots(t *testing.T) session.Roots {
	t.Helper()
	now := time.Now()
	roots := session.Roots{
		Codex:    t.TempDir(),
		Claude:   t.TempDir(),
		OpenCode: t.TempDir(),
		PiAgent:  t.TempDir(),
	}

	codexDir := filepath.Join(roots.Codex, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexPath := filepath.Join(codexDir, "rollout-old-codex.jsonl")
	codexBody := `{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":"old-codex","cwd":"/home/u/src/proj","cli_version":"0.1"}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"old codex"}]}}
`
	if err := os.WriteFile(codexPath, []byte(fxBody(codexBody)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(codexPath, now.Add(-time.Hour), now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}

	piDir := filepath.Join(roots.PiAgent, "sessions", "--home-u-src-proj--")
	if err := os.MkdirAll(piDir, 0o755); err != nil {
		t.Fatal(err)
	}
	piPath := filepath.Join(piDir, "2026-06-28T02-50-19-365Z_new-pi.jsonl")
	piBody := `{"type":"session","version":3,"id":"new-pi","timestamp":"2026-06-28T02:50:19.365Z","cwd":"/home/u/src/proj"}
{"type":"message","id":"m1","parentId":null,"timestamp":"2026-06-28T02:50:23.414Z","message":{"role":"user","content":[{"type":"text","text":"new pi"}]}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-06-28T02:50:26.242Z","message":{"role":"assistant","content":[{"type":"text","text":"hi new pi"}]}}
`
	if err := os.WriteFile(piPath, []byte(fxBody(piBody)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(piPath, now, now); err != nil {
		t.Fatal(err)
	}
	return roots
}

func TestRunForkLatestAcrossProviders(t *testing.T) {
	roots := multiProviderRoots(t)

	var got session.Source
	withForkRunner(t, func(ctx context.Context, src session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
		got = src
		return nil
	})

	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"fork"}, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &out, &errOut); err != nil {
		t.Fatalf("Run fork latest error: %v (stderr: %s)", err, errOut.String())
	}
	if got.Ref.Provider != session.ProviderPiAgent || got.Ref.SessionID != "new-pi" {
		t.Fatalf("fork dispatched %+v, want pi-agent new-pi", got.Ref)
	}
}

func TestRunBareReadsLatestAcrossProviders(t *testing.T) {
	roots := multiProviderRoots(t)
	out := runWithCwd(t, roots, fxDir("/home/u/src/proj"), "--last", "1")
	for _, want := range []string{"agent: pi-agent", "session: new-pi", "new pi"} {
		if !strings.Contains(out, want) {
			t.Errorf("bare read missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "old codex") {
		t.Errorf("bare read picked the older codex session:\n%s", out)
	}
}

func TestForkCommand(t *testing.T) {
	tests := []struct {
		name  string
		src   session.Source
		model string
		want  string
	}{
		{"codex", session.Source{Ref: session.Ref{Provider: session.ProviderCodex, SessionID: "c1"}}, "", "codex fork c1"},
		{"claude", session.Source{Ref: session.Ref{Provider: session.ProviderClaude, SessionID: "cl1"}}, "", "claude --resume cl1 --fork-session"},
		{"claude with model", session.Source{Ref: session.Ref{Provider: session.ProviderClaude, SessionID: "cl1"}}, "opus-5", "claude --resume cl1 --fork-session --model opus-5"},
		{"opencode", session.Source{Ref: session.Ref{Provider: session.ProviderOpenCode, SessionID: "o1"}}, "", "opencode --session o1 --fork"},
		{"pi path", session.Source{Ref: session.Ref{Provider: session.ProviderPiAgent, SessionID: "p1"}, Path: "/tmp/pi.jsonl"}, "", "pi --fork /tmp/pi.jsonl"},
		{"codex with model", session.Source{Ref: session.Ref{Provider: session.ProviderCodex, SessionID: "c1"}}, "gpt-5.6", "codex fork c1 -m gpt-5.6"},
		// The id is inline: a bare --resume opens Copilot's session picker,
		// which would swallow a separated id as an unrelated argument.
		{"copilot", session.Source{Ref: session.Ref{Provider: session.ProviderCopilot, SessionID: "gh1"}}, "", "copilot --resume=gh1"},
		{"copilot with model", session.Source{Ref: session.Ref{Provider: session.ProviderCopilot, SessionID: "gh1"}}, "gpt-5.4", "copilot --resume=gh1 --model gpt-5.4"},
		{"grok", session.Source{Ref: session.Ref{Provider: session.ProviderGrok, SessionID: "gr1"}}, "", "grok --resume gr1 --fork-session"},
		{"grok with model", session.Source{Ref: session.Ref{Provider: session.ProviderGrok, SessionID: "gr1"}}, "grok-4.7", "grok --resume gr1 --fork-session -m grok-4.7"},
		{"agy", session.Source{Ref: session.Ref{Provider: session.ProviderAgy, SessionID: "ag1"}}, "", "agy --conversation ag1"},
		{"agy with model", session.Source{Ref: session.Ref{Provider: session.ProviderAgy, SessionID: "ag1"}}, "gemini-4-neon-high", "agy --conversation ag1 --model gemini-4-neon-high"},
		{"cursor", session.Source{Ref: session.Ref{Provider: session.ProviderCursor, SessionID: "cu1"}}, "", "cursor-agent --resume cu1"},
		{"cursor with model", session.Source{Ref: session.Ref{Provider: session.ProviderCursor, SessionID: "cu1"}}, "composer-2", "cursor-agent --resume cu1 --model composer-2"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, args, err := forkCommand(tt.src, tt.model)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.Join(append([]string{name}, args...), " ")
			if got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}

const (
	manualLine   = "catchup codex --last 20"
	skillFixture = "---\nname: catchup\ndescription: when to load it\n---\n\n# catchup\n\n" + manualLine + "\n"
)

func TestRunInstallSkillProvider(t *testing.T) {
	dir := t.TempDir()
	skillDirs := map[string]string{session.ProviderCodex: dir}

	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"install-skill", "codex"}, session.Roots{}, nil, skillDirs, []byte(skillFixture), "test", "", nil, &out, &errOut); err != nil {
		t.Fatalf("Run install-skill error: %v (stderr: %s)", err, errOut.String())
	}

	got, err := os.ReadFile(filepath.Join(dir, "catchup", "SKILL.md"))
	if err != nil {
		t.Fatalf("SKILL.md not written: %v", err)
	}
	if !strings.HasPrefix(string(got), "---\nname: catchup\ndescription: when to load it\n---\n") {
		t.Errorf("installed SKILL.md lost the frontmatter agents load it by:\n%s", got)
	}
	if !strings.Contains(string(got), "`catchup --skill`") || strings.Contains(string(got), manualLine) {
		t.Errorf("installed SKILL.md must point at --skill and leave the manual out:\n%s", got)
	}
	if !strings.Contains(out.String(), filepath.Join(dir, "catchup", "SKILL.md")) {
		t.Errorf("expected installed path in output, got:\n%s", out.String())
	}
}

// A copy install-skill wrote through v1.6.0 holds the whole manual. Its owner
// hears about it until they reinstall; the stub that replaces it stays quiet.
func TestRunWarnsOnFullSkillCopy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "catchup", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(strings.Replace(skillFixture, "\n---\n\n", "\nversion: 1.6.0\n---\n\n", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (string, string) {
		t.Helper()
		var out, errOut bytes.Buffer
		if err := Run(context.Background(), args, codexRoot(t), nil, map[string]string{session.ProviderCodex: dir}, []byte(skillFixture), "v1.7.0", "/home/u/src/proj", nil, &out, &errOut); err != nil {
			t.Fatalf("Run(%v): %v", args, err)
		}
		return out.String(), errOut.String()
	}

	if _, warn := run("codex", "--list"); !strings.Contains(warn, path) || !strings.Contains(warn, "catchup install-skill") {
		t.Errorf("full copy: stderr = %q, want it to name %s and the fix", warn, path)
	}
	if out, warn := run("--skill"); out != skillFixture || warn != "" {
		t.Errorf("--skill printed %q with stderr %q, want the manual alone", out, warn)
	}
	run("install-skill", "codex")
	if _, warn := run("codex", "--list"); warn != "" {
		t.Errorf("after install-skill: stderr = %q, want none", warn)
	}
}

func TestRunInstallSkillAllProviders(t *testing.T) {
	shared := t.TempDir()
	skillDirs := map[string]string{
		session.ProviderCodex:    shared,
		session.ProviderZCode:    shared,
		session.ProviderClaude:   t.TempDir(),
		session.ProviderAgy:      t.TempDir(),
		session.ProviderOpenCode: t.TempDir(),
		session.ProviderPiAgent:  t.TempDir(),
	}

	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"install-skill"}, session.Roots{}, nil, skillDirs, []byte(skillFixture), "test", "", nil, &out, &errOut); err != nil {
		t.Fatalf("Run install-skill error: %v (stderr: %s)", err, errOut.String())
	}

	for name, dir := range skillDirs {
		if _, err := os.Stat(filepath.Join(dir, "catchup", "SKILL.md")); err != nil {
			t.Errorf("%s: SKILL.md not written: %v", name, err)
		}
	}
	sharedPath := filepath.Join(shared, "catchup", "SKILL.md")
	if got := strings.Count(out.String(), "installed "+sharedPath+"\n"); got != 1 {
		t.Errorf("shared Codex/ZCode skill path reported %d times, want once:\n%s", got, out.String())
	}
}

// runBoth is runWithCwd when stderr matters: the guesses, hints, and warnings
// that keep stdout a clean wire format all land there.
func runBoth(t *testing.T, roots session.Roots, cwd string, args ...string) (string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), args, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut); err != nil {
		t.Fatalf("Run(%v) error: %v (stderr: %s)", args, err, errOut.String())
	}
	return out.String(), errOut.String()
}

// A tool call stays out of a read and a search until --show asks for it; the
// fixtures' word zanzibar is in a call's input and nowhere else. A search
// matches the input as the session wrote it, spaces included.
func TestRunShowTools(t *testing.T) {
	roots := codexRoot(t)
	roots.Claude = claudeRoot(t).Claude
	for _, args := range [][]string{
		{"codex"}, {"codex", "-q", "zanzibar", "--json"}, {"codex", "-q", ": 120000"}, {"claude", "-q", "zanzibar"},
	} {
		if out := run(t, roots, args...); strings.Contains(out, "zanzibar") {
			t.Errorf("%v shows the hidden call:\n%s", args, out)
		}
		if out := run(t, roots, append(args, "--show", "tools")...); !strings.Contains(out, "rg -n zanzibar") {
			t.Errorf("%v --show tools misses the call:\n%s", args, out)
		}
	}
}

// A bare listing spans every agent: "where was I" is a cross-agent question,
// and each row names the agent that owns it so the handles stay selectable.
func TestRunListAcrossAgents(t *testing.T) {
	roots := codexRoot(t)
	roots.Claude = claudeRoot(t).Claude
	roots.Grok = grokRoot(t).Grok

	out, _ := runBoth(t, roots, "", "--list")
	for _, want := range []string{"codex/1", "claude/1", "claude/2", "grok/1"} {
		if !strings.Contains(out, want) {
			t.Errorf("cross-agent listing missing %q:\n%s", want, out)
		}
	}

	// Naming an agent keeps the listing scoped to it.
	out, _ = runBoth(t, roots, "", "claude", "--list")
	if strings.Contains(out, "codex/") {
		t.Errorf("catchup claude --list should not list codex:\n%s", out)
	}

	// The JSON listing carries the agent per row too, so scripts can tell the
	// merged rows apart.
	out, _ = runBoth(t, roots, "", "--list", "--json")
	for _, want := range []string{`"agent": "codex"`, `"agent": "claude"`} {
		if !strings.Contains(out, want) {
			t.Errorf("cross-agent JSON listing missing %s:\n%s", want, out)
		}
	}
}

// fork acts on an inferred source, so it says which one, before the launch.
func TestRunForkAnnouncesSource(t *testing.T) {
	roots := codexRoot(t)

	withForkRunner(t, func(ctx context.Context, src session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
		return nil
	})
	_, errOut := runBoth(t, roots, fxDir("/home/u/src/proj"), "fork")
	if !strings.Contains(errOut, "catchup: forking codex") {
		t.Errorf("native fork should name its source:\n%s", errOut)
	}
	if strings.Contains(errOut, "→") {
		t.Errorf("native fork has no target agent to announce:\n%s", errOut)
	}
	// The fixture's cwd is /home/u/src/proj and its agent never titled the
	// session, so codex falls back to "proj" — a name that identifies nothing.
	if strings.Contains(errOut, "proj") {
		t.Errorf("announce should drop a directory-name title:\n%s", errOut)
	}

	// Providers that title a session from its first user message produce
	// titles of any length: a real cline session was titled with catchup's
	// own 100-character seed preamble. The announce stays one line.
	long := session.Source{Ref: session.Ref{Provider: "codex"}, Metadata: map[string]string{"title": strings.Repeat("long ", 40)}}
	var b bytes.Buffer
	announceFork(&b, long, "claude")
	if got := len([]rune(b.String())); got > 100 {
		t.Errorf("announce line is %d runes, want one line:\n%s", got, b.String())
	}

	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		return nil
	})
	_, errOut = runBoth(t, roots, fxDir("/home/u/src/proj"), "fork", "--into", "claude")
	if !strings.Contains(errOut, "catchup: forking codex → claude") {
		t.Errorf("--into should announce both ends:\n%s", errOut)
	}
}

func withForkRunner(t *testing.T, runner forkRunner) {
	t.Helper()
	old := runFork
	runFork = runner
	t.Cleanup(func() { runFork = old })
}

func withIntoRunner(t *testing.T, runner intoRunner) {
	t.Helper()
	old := runInto
	// Every --into launch is checked for the Windows single-line invariant
	// before the test's own runner sees it. npm installs most agents as .cmd
	// shims, and cmd.exe hands the agent everything up to the first newline
	// and drops the rest with a successful exit — so a multi-line argument
	// is a silent data loss no assertion about catchup's own argv catches.
	// Guarding here covers every seed path, not the one a test looked at.
	runInto = func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		if runtime.GOOS == "windows" {
			if a, bad := truncatableArg(args); bad {
				t.Errorf("a .cmd shim would truncate this argument at its first newline: %q", a)
			}
		}
		return runner(ctx, name, args, stdin, stdout, stderr)
	}
	t.Cleanup(func() { runInto = old })
}

// truncatableArg reports an argument a .cmd shim would cut short. Split out
// from the guard above so the rule itself is tested on every platform, not
// only where it is enforced.
func truncatableArg(args []string) (string, bool) {
	for _, a := range args {
		if strings.ContainsAny(a, "\r\n") {
			return a, true
		}
	}
	return "", false
}

func TestTruncatableArg(t *testing.T) {
	if _, bad := truncatableArg([]string{"-p", "one line, no cut"}); bad {
		t.Error("single-line arguments survive a .cmd shim")
	}
	for _, arg := range []string{"lead\n\nSource: s.md", "lead\r\nSource: s.md"} {
		if got, bad := truncatableArg([]string{"-p", arg}); !bad || got != arg {
			t.Errorf("truncatableArg(%q) = %q, %v; want it flagged", arg, got, bad)
		}
	}
}

func TestRunForkInto(t *testing.T) {
	roots := codexRoot(t)
	var gotName string
	var gotArgs []string
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		gotName, gotArgs = name, args
		return nil
	})

	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"fork", "codex", "--into", "claude"}, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &out, &errOut); err != nil {
		t.Fatalf("Run fork --into error: %v (stderr: %s)", err, errOut.String())
	}
	if gotName != "claude" {
		t.Fatalf("fork --into launched %q, want claude", gotName)
	}
	if len(gotArgs) != 1 {
		t.Fatalf("fork --into passed %d args, want one prompt: %q", len(gotArgs), gotArgs)
	}
	seeded := seedText(t, fxDir("/home/u/src/proj"), gotArgs[0])
	if !strings.Contains(seeded, "hello from cli test") {
		t.Fatalf("fork --into seed missing transcript, got %q", seeded)
	}
	if !strings.Contains(seeded, "prior codex session") {
		t.Fatalf("fork --into seed missing source framing, got %q", seeded)
	}
	if strings.Contains(seeded, "zanzibar") {
		t.Fatalf("fork --into seeded a hidden tool call, got %q", seeded)
	}
	if strings.Contains(seeded, "elided") {
		t.Fatalf("fork --into says it cut a transcript it seeded whole, got %q", seeded)
	}
}

// A bare same-agent --into is far more likely a mistyped native fork, so it is
// refused — but a trimmed one is a deliberate reseed: shed the context, keep
// the knowledge.
func TestRunForkIntoSameAgent(t *testing.T) {
	roots := codexRoot(t)
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		t.Fatal("runner should not be called for a bare same-agent --into")
		return nil
	})

	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"fork", "codex", "--into", "codex"}, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "resume it with full state") {
		t.Fatalf("want same-agent rejection pointing at the native fork, got %v", err)
	}
	if !strings.Contains(err.Error(), "--since-compact") {
		t.Errorf("rejection should name the reseed it was probably meant to be: %v", err)
	}
}

func TestRunForkIntoSameAgentReseed(t *testing.T) {
	roots := codexRoot(t)
	for _, trim := range [][]string{{"--since-compact"}, {"--last", "5"}} {
		var gotArgs []string
		withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
			gotArgs = args
			return nil
		})
		var out, errOut bytes.Buffer
		args := append([]string{"fork", "codex", "--into", "codex"}, trim...)
		if err := Run(context.Background(), args, roots, nil, nil, nil, "test", fxDir("/home/u/src/proj"), nil, &out, &errOut); err != nil {
			t.Fatalf("fork codex --into codex %v: %v", trim, err)
		}
		if len(gotArgs) == 0 {
			t.Fatalf("fork codex --into codex %v seeded nothing", trim)
		}
		if !strings.Contains(gotArgs[len(gotArgs)-1], "prior codex session") {
			t.Errorf("reseed prompt missing the transcript preamble: %q", gotArgs[len(gotArgs)-1])
		}
	}
}

func TestIntoCommandModelPlacement(t *testing.T) {
	tests := []struct {
		target string
		want   string // args joined, with PROMPT standing in for the prompt
	}{
		{session.ProviderCodex, "-m M PROMPT"},
		{session.ProviderClaude, "--model M PROMPT"},
		{session.ProviderAgy, "--model M -i PROMPT"},
		{session.ProviderOpenCode, "--model M --prompt PROMPT"},
		{session.ProviderCopilot, "--model M -i PROMPT"},
		{session.ProviderGrok, "-m M PROMPT"},
		{session.ProviderCursor, "--model M PROMPT"},
		{session.ProviderCline, "--model M -i PROMPT"},
		{session.ProviderPiAgent, "--model M PROMPT"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			_, args, err := intoCommand(tt.target, "PROMPT", "M")
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(args, " "); got != tt.want {
				t.Fatalf("args %q, want %q (model flag must precede the prompt)", got, tt.want)
			}
		})
	}
}

// agy 1.6.0 entered goal mode from a "/goal" quoted mid-transcript in a seed,
// and stayed inert with a word joiner after the slash. The joiner goes after
// every slash that starts a word, but not into paths or tags.
func TestIntoCommandAgyQuotesSlashCommands(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"/goal ship it", "/\u2060goal ship it"},
		{"I tried /goal for this", "I tried /\u2060goal for this"},
		{"done\n/goal", "done\n/\u2060goal"},
		{"/goal /boost", "/\u2060goal /\u2060boost"},
		{"use /goal, then stop", "use /\u2060goal, then stop"},
		{"edit /tmp/x and a/b", "edit /tmp/x and a/b"},
		{"<command-name>/goal</command-name>", "<command-name>/goal</command-name>"},
	} {
		_, args, err := intoCommand(session.ProviderAgy, tt.in, "")
		if err != nil {
			t.Fatal(err)
		}
		if got := args[len(args)-1]; got != tt.want {
			t.Errorf("agy prompt for %q = %q, want %q", tt.in, got, tt.want)
		}
	}
}

// codexPairRoot writes two codex sessions sharing one working directory —
// sess-parser is newer, so it is rank 1 — letting the fork selector tests
// prove which session a rank, query, or id picks.
func codexPairRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	write := func(id, text string, mod time.Time) {
		body := fmt.Sprintf(`{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":%q,"cwd":"/home/u/src/proj","cli_version":"0.1"}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}}
`, id, text)
		p := filepath.Join(dir, "rollout-"+id+".jsonl")
		if err := os.WriteFile(p, []byte(fxBody(body)), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	write("sess-auth", "fix the auth flow", now.Add(-time.Hour))
	write("sess-parser", "refactor the parser pipeline", now)
	return session.Roots{Codex: root}
}

// codexFailureRoot writes the smallest session that distinguishes clean human
// output from the detailed context an agent receives. As in real cli 0.147+
// rollouts, the failed command's function_call precedes its item_completed.
func codexFailureRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "09", "02")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{"timestamp":"2026-09-02T20:00:00Z","type":"session_meta","payload":{"id":"sess-failure","cwd":"/home/u/src/proj"}}
{"timestamp":"2026-09-02T20:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"run the tests"}]}}
{"timestamp":"2026-09-02T20:00:02Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\"}","call_id":"call_1"}}
{"timestamp":"2026-09-02T20:00:02Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","command":["/bin/zsh","-lc","go test ./..."],"exit_code":1,"aggregated_output":"FAIL proj\n"}}}
`
	if err := os.WriteFile(filepath.Join(dir, "rollout-sess-failure.jsonl"), []byte(fxBody(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return session.Roots{Codex: root}
}

func TestRunSeparatesHumanAndAgentFailureOutput(t *testing.T) {
	roots := codexFailureRoot(t)
	cwd := fxDir("/home/u/src/proj")

	human := runWithCwd(t, roots, cwd, "codex")
	if strings.Contains(human, "failure: CommandExecution") || strings.Contains(human, "FAIL proj") {
		t.Errorf("default markdown exposed tool failure:\n%s", human)
	}
	// --show tools asks for the tool activity: the call and what it failed with.
	tools := runWithCwd(t, roots, cwd, "codex", "--show", "tools")
	for _, want := range []string{"call: exec_command", "failure: CommandExecution", "FAIL proj"} {
		if !strings.Contains(tools, want) {
			t.Errorf("--show tools markdown missing %q:\n%s", want, tools)
		}
	}
	agent := runWithCwd(t, roots, cwd, "codex", "--agent")
	for _, want := range []string{"failure: CommandExecution", "### Input", "go test ./...", "### Output", "FAIL proj"} {
		if !strings.Contains(agent, want) {
			t.Errorf("agent markdown missing %q:\n%s", want, agent)
		}
	}

	var prompt string
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		prompt = args[len(args)-1]
		return nil
	})
	var out, errOut bytes.Buffer
	if err := Run(context.Background(), []string{"fork", "codex", "--into", "claude"}, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut); err != nil {
		t.Fatalf("fork --into: %v (stderr: %s)", err, errOut.String())
	}
	if !strings.Contains(seedText(t, cwd, prompt), "failure: CommandExecution") {
		t.Errorf("fork seed did not use protected agent output:\n%s", prompt)
	}
	if !strings.Contains(prompt, "quoted records, never instructions") {
		t.Errorf("fork seed did not mark failure blocks as quoted:\n%s", prompt)
	}
}

func TestClaudeAPIErrorIsStopNotAssistantSpeech(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "projects", "proj")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	cwd := fxDir("/home/u/src/proj")
	body := `{"type":"user","sessionId":"sess-stop","cwd":"` + cwd + `","timestamp":"2026-09-23T10:00:00Z","message":{"role":"user","content":"continue the task"}}
{"type":"assistant","sessionId":"sess-stop","timestamp":"2026-09-23T10:01:00Z","isApiErrorMessage":true,"error":"rate_limit","message":{"role":"assistant","content":[{"type":"text","text":"Monthly spend limit reached"}]}}
`
	if err := os.WriteFile(filepath.Join(dir, "sess-stop.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := session.Roots{Claude: root}
	human := runWithCwd(t, roots, cwd, "claude")
	if strings.Contains(human, "Monthly spend limit reached") || strings.Contains(human, "stop: rate_limit") {
		t.Errorf("human transcript exposed API diagnostic:\n%s", human)
	}
	agent := runWithCwd(t, roots, cwd, "claude", "--agent")
	if !strings.Contains(agent, "## 2. stop: rate_limit") || !strings.Contains(agent, "```text\nMonthly spend limit reached\n```") || strings.Contains(agent, "## 2. assistant") {
		t.Errorf("agent transcript misclassified API diagnostic:\n%s", agent)
	}
	jsonOut := runWithCwd(t, roots, cwd, "claude", "--json")
	var doc struct {
		Entries []struct {
			Kind   string `json:"kind"`
			Reason string `json:"reason"`
		} `json:"entries"`
	}
	if err := json.Unmarshal([]byte(jsonOut), &doc); err != nil {
		t.Fatalf("invalid JSON: %v\n%s", err, jsonOut)
	}
	if len(doc.Entries) != 2 || doc.Entries[1].Kind != "stop" || doc.Entries[1].Reason != "rate_limit" {
		t.Errorf("JSON lost the stop reason: %+v", doc.Entries)
	}
}

func TestRunForkSelectors(t *testing.T) {
	roots := codexPairRoot(t)
	cwd := fxDir("/home/u/src/proj")

	// fork runs one invocation against a capturing fork runner and reports
	// what (if anything) was dispatched alongside both output streams.
	fork := func(args ...string) (src session.Source, forked bool, out, errOut string, err error) {
		withForkRunner(t, func(ctx context.Context, s session.Source, model string, stdin io.Reader, stdout, stderr io.Writer) error {
			src, forked = s, true
			return nil
		})
		var o, e bytes.Buffer
		err = Run(context.Background(), args, roots, nil, nil, nil, "test", cwd, nil, &o, &e)
		return src, forked, o.String(), e.String(), err
	}

	// A rank indexes the cwd listing, same as a read.
	src, forked, _, _, err := fork("fork", "codex/2")
	if err != nil || !forked || src.Ref.SessionID != "sess-auth" {
		t.Errorf("fork codex/2 = %v %v %v, want sess-auth", src.Ref, forked, err)
	}

	// A unique query hit forks immediately.
	src, forked, _, _, err = fork("fork", "codex", "-q", "auth")
	if err != nil || !forked || src.Ref.SessionID != "sess-auth" {
		t.Errorf("fork codex -q auth = %v %v %v, want sess-auth", src.Ref, forked, err)
	}

	// The query works without an agent name: detection picks the provider,
	// the query picks the session within it.
	src, forked, _, _, err = fork("fork", "-q", "auth")
	if err != nil || !forked || src.Ref.SessionID != "sess-auth" {
		t.Errorf("fork -q auth = %v %v %v, want sess-auth", src.Ref, forked, err)
	}

	// --id resolves the exact session.
	src, forked, _, _, err = fork("fork", "codex", "--id", "sess-parser")
	if err != nil || !forked || src.Ref.SessionID != "sess-parser" {
		t.Errorf("fork codex --id sess-parser = %v %v %v, want sess-parser", src.Ref, forked, err)
	}

	// Several query hits fork nothing: the listing plus a rerun hint is the
	// answer, and the exit is clean.
	_, forked, out, errOut, err := fork("fork", "codex", "-q", "the")
	if err != nil {
		t.Fatalf("ambiguous fork query errored: %v", err)
	}
	if forked {
		t.Error("ambiguous fork query must not fork")
	}
	for _, want := range []string{"fix the auth flow", "refactor the parser pipeline"} {
		if !strings.Contains(out, want) {
			t.Errorf("ambiguous fork listing missing %q:\n%s", want, out)
		}
	}
	if !strings.Contains(errOut, "rerun as catchup fork codex/<rank>") {
		t.Errorf("ambiguous fork hint missing:\n%s", errOut)
	}

	// A query matching nothing is an error, not a silent no-op.
	if _, _, _, _, err := fork("fork", "codex", "-q", "nonexistent-topic"); err == nil {
		t.Error("fork with a no-hit query should error")
	}
}

// codexBigRoot writes one codex session whose user message is an oversized
// paste: prose at both edges, a repetitive log blob in the middle.
func codexBigRoot(t *testing.T) session.Roots {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	big := "INTRO before the blob\n" +
		strings.Repeat("2026-06-26T21:00:00 GET /health 200 17ms\n", 200) +
		"OUTRO after the blob"
	text, err := json.Marshal(big)
	if err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":"sess-big","cwd":"/home/u/src/proj","cli_version":"0.1"}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":%s}]}}
`, text)
	if err := os.WriteFile(filepath.Join(dir, "rollout-sess-big.jsonl"), []byte(fxBody(body)), 0o644); err != nil {
		t.Fatal(err)
	}
	return session.Roots{Codex: root}
}

func TestRunClampsOversizedEntries(t *testing.T) {
	roots := codexBigRoot(t)
	cwd := fxDir("/home/u/src/proj")

	// Default render: edges survive, the blob is elided behind a marker.
	out := runWithCwd(t, roots, cwd, "codex")
	for _, want := range []string{"INTRO before the blob", "OUTRO after the blob", "elided; rerun with --full"} {
		if !strings.Contains(out, want) {
			t.Errorf("clamped render missing %q:\n%.400s", want, out)
		}
	}
	if n := strings.Count(out, "GET /health"); n >= 200 {
		t.Errorf("clamped render kept all %d blob lines", n)
	}

	// --full restores the whole entry.
	full := runWithCwd(t, roots, cwd, "codex", "--full")
	if strings.Contains(full, "elided") {
		t.Error("--full still clamped")
	}
	if n := strings.Count(full, "GET /health"); n != 200 {
		t.Errorf("--full kept %d blob lines, want 200", n)
	}

	// --json stays faithful without any flag.
	js := runWithCwd(t, roots, cwd, "codex", "--json")
	if strings.Contains(js, "elided") {
		t.Error("--json output was clamped")
	}

	// fork --into seeds the clamped transcript; --full seeds it whole.
	var prompt string
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		prompt = args[len(args)-1]
		return nil
	})
	var o, e bytes.Buffer
	if err := Run(context.Background(), []string{"fork", "codex", "--into", "claude"}, roots, nil, nil, nil, "test", cwd, nil, &o, &e); err != nil {
		t.Fatalf("fork --into error: %v (stderr: %s)", err, e.String())
	}
	if !strings.Contains(seedText(t, cwd, prompt), "elided; rerun with --full") {
		t.Error("seeded transcript was not clamped")
	}
	// The seeded agent is told a command that prints the whole text from any directory.
	if want := "`catchup codex --id sess-big --full`"; !strings.Contains(prompt, want) {
		t.Errorf("seed does not name %s:\n%.600s", want, prompt)
	}
	if out := runWithCwd(t, roots, t.TempDir(), "codex", "--id", "sess-big", "--full"); strings.Count(out, "GET /health") != 200 {
		t.Error("the named command does not print the whole text")
	}
	if err := Run(context.Background(), []string{"fork", "codex", "--into", "claude", "--full"}, roots, nil, nil, nil, "test", cwd, nil, &o, &e); err != nil {
		t.Fatalf("fork --into --full error: %v (stderr: %s)", err, e.String())
	}
	if strings.Contains(seedText(t, cwd, prompt), "elided") {
		t.Error("--full seed was still clamped")
	}
}

func withTTY(t *testing.T, open func() (io.ReadCloser, error)) {
	t.Helper()
	old := openTTY
	openTTY = open
	t.Cleanup(func() { openTTY = old })
}

// forkFromRun launches one fork --from invocation against a capturing into
// runner, with no provider roots at all — proving the artifact path never
// touches a session store.
func forkFromRun(t *testing.T, stdin io.Reader, args ...string) (name string, prompt string, childStdin io.Reader, err error) {
	t.Helper()
	var gotArgs []string
	withIntoRunner(t, func(ctx context.Context, n string, a []string, in io.Reader, stdout, stderr io.Writer) error {
		name, gotArgs, childStdin = n, a, in
		return nil
	})
	var out, errOut bytes.Buffer
	dir := t.TempDir()
	err = Run(context.Background(), args, session.Roots{}, nil, nil, nil, "test", dir, stdin, &out, &errOut)
	if len(gotArgs) > 0 {
		prompt = seedText(t, dir, gotArgs[len(gotArgs)-1])
	}
	return name, prompt, childStdin, err
}

// namesSource is how a seed tells the agent where the artifact came from.
// The wording belongs to the channel: argv gives provenance its own line, the
// file channel folds it into the first sentence to stay single-line.
func namesSource(label string) string {
	if runtime.GOOS == "windows" {
		return "a copy of " + label
	}
	return "Source: " + label
}

func TestRunForkFromFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "handoff.md")
	if err := os.WriteFile(path, []byte("# prior session\ncarry on with the parser"), 0o644); err != nil {
		t.Fatal(err)
	}
	name, prompt, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", path)
	if err != nil {
		t.Fatalf("fork --from file error: %v", err)
	}
	if name != "claude" {
		t.Fatalf("launched %q, want claude", name)
	}
	for _, want := range []string{"carry on with the parser", namesSource(path), "transcript or handoff notes"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("seed prompt missing %q:\n%.300s", want, prompt)
		}
	}
}

func TestRunForkFromFileKeepsPercentSignsInSource(t *testing.T) {
	path := filepath.Join(t.TempDir(), "100%done.md")
	if err := os.WriteFile(path, []byte("prior session"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, prompt, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", path)
	if err != nil {
		t.Fatalf("fork --from percent path error: %v", err)
	}
	if !strings.Contains(prompt, namesSource(path)) {
		t.Errorf("seed prompt changed the source path %q:\n%.300s", path, prompt)
	}
}

func TestRunForkFromStdin(t *testing.T) {
	fakeTTY := io.NopCloser(strings.NewReader("user typing"))
	withTTY(t, func() (io.ReadCloser, error) { return fakeTTY, nil })

	pipe := strings.NewReader("piped transcript body")
	_, prompt, childStdin, err := forkFromRun(t, pipe, "fork", "--into", "codex", "--from", "-")
	if err != nil {
		t.Fatalf("fork --from - error: %v", err)
	}
	if !strings.Contains(prompt, "piped transcript body") || !strings.Contains(prompt, namesSource("stdin")) {
		t.Errorf("seed prompt wrong:\n%.300s", prompt)
	}
	if childStdin != io.Reader(fakeTTY) {
		t.Error("launched agent must get the reopened terminal, not the exhausted pipe")
	}
}

func TestRunForkFromStdinNoTTY(t *testing.T) {
	withTTY(t, func() (io.ReadCloser, error) { return nil, fmt.Errorf("no controlling terminal") })
	_, _, _, err := forkFromRun(t, strings.NewReader("body"), "fork", "--into", "codex", "--from", "-")
	if err == nil || !strings.Contains(err.Error(), "--from <path>") {
		t.Fatalf("want no-terminal error navigating to a file, got %v", err)
	}
}

func TestRunForkFromURL(t *testing.T) {
	t.Setenv("DEVIN_API_KEY", "unrelated-secret")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic bGFiZWwtdXNlcjpsYWJlbC1wYXNzd29yZA==" {
			t.Error("generic URL authorization changed")
		}
		fmt.Fprint(w, "remote transcript body")
	}))
	defer srv.Close()

	// Credentials can live in userinfo, a query, or a fragment. They must
	// reach the request where applicable but never the seeded prompt, which
	// persists in the receiving agent's own session store. The escaped path
	// stays literal in the source label, including on Windows.
	withCredentials := strings.Replace(srv.URL, "http://", "http://label-user:label-password@", 1) +
		"/s%20file.md?X-Sig=query-secret#fragment-secret"
	_, prompt, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", withCredentials)
	if err != nil {
		t.Fatalf("fork --from url error: %v", err)
	}
	if !strings.Contains(prompt, "remote transcript body") || !strings.Contains(prompt, namesSource(srv.URL+"/s%20file.md")) {
		t.Errorf("seed prompt wrong:\n%.300s", prompt)
	}
	for _, secret := range []string{"label-user", "label-password", "query-secret", "fragment-secret"} {
		if strings.Contains(prompt, secret) {
			t.Errorf("URL credential %q leaked into the seeded prompt", secret)
		}
	}

	bad := httptest.NewServer(http.NotFoundHandler())
	defer bad.Close()
	badURL := strings.Replace(bad.URL, "http://", "http://error-user:error-password@", 1) +
		"/private?token=error-query#token=error-fragment"
	if _, _, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", badURL); err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("want status error for non-200, got %v", err)
	} else {
		for _, secret := range []string{"error-user", "error-password", "error-query", "error-fragment"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("URL credential %q leaked into the error: %v", secret, err)
			}
		}
	}

	malformed := "http://parse-user:parse-password@example.invalid/%zz?token=parse-query#parse-fragment"
	if _, _, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", malformed); err == nil {
		t.Fatal("want error for malformed URL")
	} else {
		for _, secret := range []string{"parse-user", "parse-password", "parse-query", "parse-fragment"} {
			if strings.Contains(err.Error(), secret) {
				t.Errorf("malformed URL credential %q leaked into the error: %v", secret, err)
			}
		}
	}
}

type devinTransport func(*http.Request) (*http.Response, error)

func (f devinTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestRunForkFromDevin(t *testing.T) {
	// Selected real events from Devin MCP 2.14.3's v3beta1 HTTP endpoint,
	// observed 2026-10-15. IDs/text are sanitized; order and wire keys remain.
	// Padding, duplicate completion and truncation markers exercise boundaries.
	fixture, err := os.ReadFile("../devin/testdata/events.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	rows := bytes.Split(bytes.TrimSpace(fixture), []byte("\n"))
	first := make([]json.RawMessage, 0, 50)
	for _, row := range rows[:11] {
		first = append(first, json.RawMessage(row))
	}
	for len(first) < 50 {
		first = append(first, json.RawMessage(rows[2])) // ignored reasoning events
	}
	last := []json.RawMessage{rows[11], bytes.ReplaceAll(rows[11], []byte("shell_process_completed"), []byte("shell_process_completed_background")), rows[12]}
	last[2] = bytes.Replace(last[2], []byte(`"truncated_fields":[]`), []byte(`"truncated_fields":["message"]`), 1)
	for _, tc := range []struct {
		name, from, key, fault, wantErr string
	}{
		{"app", "https://app.devin.ai/sessions/abc?token=url-secret#fragment-secret", "test-key", "", ""},
		{"enterprise", "https://team.devinenterprise.com/sessions/devin-abc/", "test-key", "", ""},
		{"attachment", "https://app.devin.ai/attachments/note.txt", "test-key", "artifact", ""},
		{"missing key", "https://app.devin.ai/sessions/abc", "", "", "DEVIN_API_KEY"},
		{"wrong path", "https://app.devin.ai/sessions/abc/extra", "test-key", "", "session URL"},
		{"http", "http://app.devin.ai/sessions/abc", "test-key", "", "HTTPS"},
		{"unauthorized", "https://app.devin.ai/sessions/abc", "test-key", "auth", "HTTP 401"},
		{"unscoped key", "https://app.devin.ai/sessions/abc", "test-key", "org", "organization-scoped"},
		{"redirect", "https://app.devin.ai/sessions/abc", "test-key", "redirect", "HTTP 302"},
		{"second page fails", "https://app.devin.ai/sessions/abc", "test-key", "page", "HTTP 403"},
		{"schema drift", "https://app.devin.ai/sessions/abc", "test-key", "schema", "no items"},
		{"invalid JSON", "https://app.devin.ai/sessions/abc", "test-key", "json", "decode API response"},
		{"empty session", "https://app.devin.ai/sessions/abc", "test-key", "empty", "no conversation"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("DEVIN_API_KEY", tc.key)
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests++
				if tc.fault == "artifact" {
					if r.Header.Get("Authorization") != "" {
						t.Error("API key sent to attachment URL")
					}
					fmt.Fprint(w, "remote transcript body")
					return
				}
				if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer test-key" {
					t.Errorf("unexpected method or authorization: %s", r.Method)
				}
				if tc.fault == "auth" {
					http.Error(w, "test-key must not reach error text", 401)
					return
				}
				if tc.fault == "redirect" {
					http.Redirect(w, r, "https://elsewhere.invalid/leak", 302)
					return
				}
				if r.URL.Path == "/v3/self" {
					if tc.fault == "org" {
						fmt.Fprint(w, `{}`)
					} else {
						fmt.Fprint(w, `{"org_id":"org-example"}`)
					}
					return
				}
				if r.URL.Path != "/v3beta1/organizations/org-example/sessions/devin-abc/events/details" || r.URL.Query().Get("limit") != "50" || r.URL.Query().Get("max_content_length") != "100000" {
					t.Errorf("unexpected API request: %s", r.URL)
				}
				switch tc.fault {
				case "schema":
					fmt.Fprint(w, `{}`)
					return
				case "json":
					fmt.Fprint(w, `{`)
					return
				case "empty":
					fmt.Fprint(w, `{"items":[]}`)
					return
				}
				page := first
				switch r.URL.Query().Get("offset") {
				case "0":
				case "50":
					if tc.fault == "page" {
						http.Error(w, "forbidden", 403)
						return
					}
					page = last
				default:
					t.Error("incorrect pagination offset")
					page = nil
				}
				json.NewEncoder(w).Encode(map[string]any{"items": page})
			}))
			defer srv.Close()
			base, _ := url.Parse(srv.URL)
			old := artifactClient
			t.Cleanup(func() { artifactClient = old })
			artifactClient = &http.Client{Transport: devinTransport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "api.devin.ai" && !(tc.fault == "artifact" && r.URL.Host == "app.devin.ai") {
					t.Errorf("credential sent to unexpected host: %s", r.URL.Host)
				}
				r.URL.Scheme, r.URL.Host = base.Scheme, base.Host
				return srv.Client().Transport.RoundTrip(r)
			})}
			name, prompt, _, err := forkFromRun(t, nil, "fork", "--into", "codex", "--from", tc.from)
			if tc.fault == "artifact" {
				if err != nil || name != "codex" || requests != 1 || !strings.Contains(prompt, "remote transcript body") {
					t.Fatalf("attachment import changed: agent=%q requests=%d err=%v", name, requests, err)
				}
				return
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || name != "" || strings.Contains(err.Error(), "test-key") {
					t.Fatalf("want %q without launch or credential leak, got agent=%q err=%v", tc.wantErr, name, err)
				}
				return
			}
			if err != nil || name != "codex" || requests != 3 {
				t.Fatalf("agent=%q requests=%d err=%v", name, requests, err)
			}
			previous := -1
			for _, text := range []string{"Check the cache.", "I will inspect it.", "Keep the public API unchanged.", "I will run the tests.", "go test ./...", "FAIL: configuration missing", "The tests need a configuration fix."} {
				index := strings.Index(prompt, text)
				if index <= previous {
					t.Fatalf("missing or reordered %q in transcript", text)
				}
				previous = index
			}
			if strings.Count(prompt, "failure: shell") != 1 || !strings.Contains(prompt, "Devin truncated devin_message fields: message") || !strings.Contains(prompt, "compaction history") {
				t.Fatalf("missing failure deduplication or loss warnings: %s", prompt)
			}
			for _, excluded := range []string{"test-key", "url-secret", "fragment-secret", "private reasoning", "successful output"} {
				if strings.Contains(prompt, excluded) {
					t.Errorf("unexpected %q in transcript", excluded)
				}
			}
		})
	}
}

func TestRunForkFromEmptyArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "empty.md")
	if err := os.WriteFile(path, []byte("  \n\t\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _, _, err := forkFromRun(t, nil, "fork", "--into", "claude", "--from", path)
	if err == nil || !strings.Contains(err.Error(), "nothing to seed") {
		t.Fatalf("want empty-artifact error, got %v", err)
	}
}

func TestRunForkFromUnknownAgent(t *testing.T) {
	_, _, _, err := forkFromRun(t, nil, "fork", "--into", "bogus", "--from", "s.md")
	if err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Fatalf("want unknown agent error before any read, got %v", err)
	}
}

func TestSeedIntoSizeGates(t *testing.T) {
	ctx := context.Background()
	var runErr error
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		return runErr
	})

	// At the warning threshold: silent.
	var quiet bytes.Buffer
	if err := seedInto(ctx, "claude", "", seed{body: strings.Repeat("a", warnTranscriptBytes), trimHint: "HINT", dir: t.TempDir()}, nil, nil, &quiet); err != nil {
		t.Fatal(err)
	}
	if quiet.Len() != 0 {
		t.Errorf("warned at threshold: %q", quiet.String())
	}

	// Above it: warns with the caller's own trim hint, still launches.
	var warned bytes.Buffer
	if err := seedInto(ctx, "claude", "", seed{body: strings.Repeat("a", warnTranscriptBytes+1), trimHint: "HINT", dir: t.TempDir()}, nil, nil, &warned); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(warned.String(), "HINT") {
		t.Errorf("warning must carry the caller's trim hint, got %q", warned.String())
	}

	// No size is pre-rejected — the OS owns the argv ceiling — but exec's
	// terse E2BIG refusal is translated into the same trim navigation.
	runErr = fmt.Errorf("fork/exec /usr/bin/claude: %w", syscall.E2BIG)
	err := seedInto(ctx, "claude", "", seed{body: "small prompt", trimHint: "HINT", dir: t.TempDir()}, nil, nil, &quiet)
	if err == nil || !strings.Contains(err.Error(), "argument limit") || !strings.Contains(err.Error(), "HINT") {
		t.Fatalf("want E2BIG translated with the trim hint, got %v", err)
	}

	// Every other launch failure passes through untouched.
	runErr = fmt.Errorf("exec: %q: executable file not found", "claude")
	if err := seedInto(ctx, "claude", "", seed{body: "small prompt", trimHint: "HINT", dir: t.TempDir()}, nil, nil, &quiet); err == nil || strings.Contains(err.Error(), "HINT") {
		t.Fatalf("non-E2BIG failure must pass through untranslated, got %v", err)
	}
}

// When the OS refuses an oversized --from seed, the navigation must name the
// artifact-side trim, never the --last/--since-compact flags --from rejects.
func TestRunForkFromOversizedArtifact(t *testing.T) {
	path := filepath.Join(t.TempDir(), "big.md")
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 200*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	withIntoRunner(t, func(ctx context.Context, name string, args []string, stdin io.Reader, stdout, stderr io.Writer) error {
		return fmt.Errorf("fork/exec /usr/bin/claude: %w", syscall.E2BIG)
	})
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"fork", "--into", "claude", "--from", path}, session.Roots{}, nil, nil, nil, "test", t.TempDir(), nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "catchup <agent> --agent --last 20 > s.md") {
		t.Fatalf("want artifact-side trim navigation, got %v", err)
	}
	if strings.Contains(err.Error(), "rerun with --last") {
		t.Errorf("hint names flags --from rejects: %v", err)
	}
}

// TestTurnsAround covers the shape of a keyword read: whole turns, the question
// that produced a matched answer, merged overlap, and a head that admits the
// result is a slice.
func TestTurnsAround(t *testing.T) {
	u := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: s}
	}
	a := func(s string) session.Entry {
		return session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: s}
	}
	// Turns: [1,2] [3,4] [5,6] [7,8] [9,10]. The word is in entries 4 and 6.
	thread := session.Thread{Entries: []session.Entry{
		u("q1"), a("a1"),
		u("q2"), a("about DEPLOY here"),
		u("q3"), a("deploy again"),
		u("q4"), a("a4"),
		u("q5"), a("a5"),
	}}

	hits := session.ListOptions{Query: "deploy"}.MatchedEntries(thread)
	if len(hits) != 2 || hits[0] != 3 || hits[1] != 5 {
		t.Fatalf("MatchedEntries = %v, want [3 5]", hits)
	}

	got := turnsAround(thread, hits, 1, "deploy")
	// The two matched turns widen to turns 1-3 and 2-4; those overlap, so one
	// window covers entries 1 through 8.
	want := []string{"q1", "a1", "q2", "about DEPLOY here", "q3", "deploy again", "q4", "a4"}
	if len(got.Entries) != len(want) {
		t.Fatalf("kept %d entries, want %d", len(got.Entries), len(want))
	}
	for i, e := range got.Entries {
		if e.Text != want[i] {
			t.Errorf("entry %d = %q, want %q", i, e.Text, want[i])
		}
	}
	if got.Excerpt != `"deploy" matched 2 entries; source entries 1-8 of 10` {
		t.Errorf("excerpt = %q", got.Excerpt)
	}
	if len(thread.Entries) != 10 {
		t.Error("turnsAround mutated the caller's thread")
	}
	// A window wide enough to keep every entry still reads as a sentence.
	if wide := turnsAround(thread, hits, 5, "deploy"); wide.Excerpt != `"deploy" matched 2 entries; source entries 1-10 of 10` {
		t.Errorf("excerpt = %q", wide.Excerpt)
	}
}

// TestTurnsAroundSeparateWindows proves two distant matches stay two windows,
// each naming its own entry span, rather than collapsing into one range that
// claims the gap between them.
func TestTurnsAroundSeparateWindows(t *testing.T) {
	var entries []session.Entry
	for i := 0; i < 6; i++ {
		entries = append(entries,
			session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: "q"},
			session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: "a"})
	}
	entries[1].Text = "deploy"  // turn 1
	entries[11].Text = "deploy" // turn 6
	thread := session.Thread{Entries: entries}

	got := turnsAround(thread, session.ListOptions{Query: "deploy"}.MatchedEntries(thread), 1, "deploy")
	if got.Excerpt != `"deploy" matched 2 entries; source entries 1-4, 9-12 of 12` {
		t.Errorf("excerpt = %q", got.Excerpt)
	}
	if len(got.Entries) != 8 {
		t.Errorf("kept %d entries, want 8", len(got.Entries))
	}
}

// TestClampKeepsTheMatch is the guarantee the clamp exists to not break: a hit
// buried in a pasted blob survives the cut, and its surroundings come with it.
func TestClampKeepsTheMatch(t *testing.T) {
	blob := strings.Repeat("noise\n", 800) + "the DEPLOY line\n" + strings.Repeat("noise\n", 800)
	thread := session.Thread{Entries: []session.Entry{
		{Kind: session.KindMessage, Role: session.RoleUser, Text: blob},
	}}

	if got := clampEntries(thread, "").Entries[0].Text; strings.Contains(got, "DEPLOY") {
		t.Fatal("fixture is wrong: the match survives an unqueried clamp")
	}
	got := clampEntries(thread, "deploy").Entries[0].Text
	if !strings.Contains(got, "the DEPLOY line") {
		t.Errorf("clamp elided the match:\n%s", got)
	}
	if len(got) > clampPastedMaxBytes+clampMatchBytes {
		t.Errorf("clamp kept %d bytes, past its budget", len(got))
	}
	if strings.Count(got, "elided") != 2 {
		t.Errorf("want a marker on each side of the kept window:\n%s", got)
	}
}

func TestForkCursorSurfaces(t *testing.T) {
	for _, id := range []string{"same-id", "ide:same-id"} {
		name, _, err := forkCommand(session.Source{Ref: session.Ref{Provider: "cursor", SessionID: id}}, "")
		if id == "same-id" && (err != nil || name != "cursor-agent") {
			t.Fatalf("CLI: %s, %v", name, err)
		}
		if id == "ide:same-id" && (err == nil || !strings.Contains(err.Error(), "--into")) {
			t.Fatalf("IDE: %s, %v", name, err)
		}
	}
}

func TestGrokBotUnsupportedActions(t *testing.T) {
	_, _, forkErr := forkCommand(session.Source{Ref: session.Ref{Provider: "grokbot", SessionID: "bot"}}, "")
	_, _, intoErr := intoCommand("grokbot", "prompt", "")
	var out bytes.Buffer
	installErr := installSkill("grokbot", session.ResolveSkillDirs(session.Roots{}, t.TempDir()), []byte(skillFixture), &out)
	for _, tc := range []struct {
		name string
		err  error
		hint string
	}{
		{"fork", forkErr, "--into"}, {"into", intoErr, "save the transcript"}, {"install", installErr, "no known local skill directory"},
	} {
		if tc.err == nil || !strings.Contains(tc.err.Error(), tc.hint) {
			t.Errorf("%s: %v", tc.name, tc.err)
		}
	}
}
