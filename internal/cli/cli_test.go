package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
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

func TestResolveRank(t *testing.T) {
	roots := claudeRoot(t)
	if out := run(t, roots, "claude/2"); !strings.Contains(out, "session: sess-old") {
		t.Errorf("rank 2 should read sess-old, got %s", out)
	}
	for target, want := range map[string]string{"claude/9": "out of range", "claude/0": "positive integer"} {
		err := Run(context.Background(), []string{target}, roots, nil, nil, nil, "test", "", nil, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v, want %q", target, err, want)
		}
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

// The caller is usually an agent with only the error to go on: it names the
// wrong word and the command that finds the right one. Nothing else is printed,
// so a fork that cannot start is never announced.
func TestMistakesNameTheNextCommand(t *testing.T) {
	roots := codexPairRoot(t)
	here, empty := fxDir("/home/u/src/proj"), fxDir("/somewhere/else")
	for _, tc := range []struct {
		cwd, args, want string
	}{
		{here, "search parser", `unknown agent "search"`},
		{here, "codex --tail 5", `unknown flag "--tail" (want --agent, --all-dirs,`},
		{here, "/2 parser", `unexpected extra argument "parser"`},
		{here, "codex/9", "(2 matching sessions); list them: catchup codex --list"},
		{here, "codex/9 --all-dirs -q parser", `(1 matching session); list them: catchup codex --all-dirs -q "parser"`},
		{here, "codex --id sess", `no session with id "sess"; full ids (newest 20, -n <N> for more): catchup codex --all-dirs --list --json`},
		{here, "fork codex --into gemini", `unknown agent "gemini"`},
		{empty, "fork codex --into gemini", `unknown agent "gemini"`},
		{empty, "codex/2", "no sessions in " + empty + "; newest is in " + here},
		{empty, "codex/2 -q parser", `no session matches "parser"; searched only codex sessions in ` + empty},
		// Agents with no history anywhere get no line.
		{empty, "--list", "no sessions found in " + empty + "\n  codex: newest is in " + here},
	} {
		var errOut bytes.Buffer
		err := Run(context.Background(), strings.Fields(tc.args), roots, nil, nil, nil, "test", tc.cwd, nil, io.Discard, &errOut)
		if err == nil || !strings.Contains(err.Error(), tc.want) || errOut.Len() > 0 {
			t.Errorf("%s: error %v, stderr %q; want only %q", tc.args, err, errOut.String(), tc.want)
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
		err := Run(context.Background(), []string{name, "--id", "x"}, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut)
		if err == nil || strings.Contains(err.Error(), "full ids") {
			t.Errorf("corrupt %s database read as a wrong id: %v", name, err)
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

	// The bare read names no agent, so it uses the cross-agent listing.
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

	for _, tc := range []struct {
		args          []string
		current, want string
	}{
		{[]string{"claude"}, "", "sess-new"},
		{[]string{"claude"}, "sess-old", "sess-old"},
		{nil, "sess-old", "sess-old"},
		{nil, "sess-unsaved", "sess-new"},
		{[]string{"claude"}, "sess-unsaved", "sess-new"},
		{[]string{"claude", "--dir", cwd}, "sess-old", "sess-new"},
		{[]string{"claude/1"}, "sess-old", "sess-new"},
	} {
		var out bytes.Buffer
		current := map[string]string{session.ProviderClaude: tc.current}
		err := Run(context.Background(), tc.args, roots, current, nil, nil, "test", cwd, nil, &out, io.Discard)
		if err != nil || !strings.Contains(out.String(), "session: "+tc.want) || (tc.want == "sess-old" && strings.Contains(out.String(), "sess-new")) {
			t.Errorf("%v with current %q: want %s, got %v, %s", tc.args, tc.current, tc.want, err, &out)
		}
	}
}

func TestRunUnknownProvider(t *testing.T) {
	var out, errOut bytes.Buffer
	err := Run(context.Background(), []string{"bogus"}, session.Roots{}, nil, nil, nil, "test", "", nil, &out, &errOut)
	if err == nil || !strings.Contains(err.Error(), "unknown agent") {
		t.Errorf("expected unknown agent error, got %v", err)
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
	if _, warn := run("codex", "--list"); strings.Contains(warn, path) {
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

func TestTranscriptByteLimit(t *testing.T) {
	roots := codexRoot(t)
	for _, format := range []string{"--md", "--agent", "--json", "--html"} {
		want := run(t, roots, "codex", format)
		n := len(want)
		if got := run(t, roots, "codex", format, fmt.Sprintf("--max-bytes=%d", n)); got != want {
			t.Fatalf("%s changed at the exact byte limit", format)
		}
		var out bytes.Buffer
		args := []string{"codex", format, "--max-bytes", fmt.Sprint(n - 1)}
		err := Run(t.Context(), args, roots, nil, nil, nil, "test", "", nil, &out, io.Discard)
		if out.Len() != 0 || err == nil || !strings.Contains(err.Error(), fmt.Sprintf("%d bytes", n)) || !strings.Contains(err.Error(), "sess-1") {
			t.Fatalf("%s over limit: wrote %d bytes, error %v", format, out.Len(), err)
		}
	}
}

func TestRepeatedQuery(t *testing.T) {
	roots := codexPairRoot(t)
	out := run(t, roots, "codex", "-q", "parser", "--query", "auth", "-q", "AUTH")
	if strings.Count(out, "sess-auth") != 1 || strings.Count(out, "sess-parser") != 1 {
		t.Fatalf("want one row per session:\n%s", out)
	}
	out = run(t, roots, "codex/2", "-q", "parser", "-q", "auth")
	if !strings.Contains(out, "fix the auth flow") || !strings.Contains(out, "excerpt:") {
		t.Fatalf("second match should show the auth exchange:\n%s", out)
	}
}

func TestSearchBreaksTiesByProviderBeforeLimit(t *testing.T) {
	roots := codexRoot(t)
	roots.Claude = claudeRoot(t).Claude
	now := time.Now()
	for _, path := range []string{
		filepath.Join(roots.Codex, "sessions", "2026", "06", "26", "rollout-sess-1.jsonl"),
		filepath.Join(roots.Claude, "projects", "proj", "sess-new.jsonl"),
	} {
		if err := os.Chtimes(path, now, now); err != nil {
			t.Fatal(err)
		}
	}
	out := run(t, roots, "-q", "zanzibar", "--show", "tools", "-n", "2")
	_, after, _ := strings.Cut(out, "codex/1")
	if !strings.Contains(after, "claude/1") || strings.Contains(out, "claude/2") {
		t.Fatalf("expected codex/1 then claude/1 on a tie:\n%s", out)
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
