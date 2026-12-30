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
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/wilbeibi/catchup/internal/session"
)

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
