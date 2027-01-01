package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/wilbeibi/catchup/internal/session"
)

func TestClampText(t *testing.T) {
	if _, ok := clampText(strings.Repeat("a", clampPastedMaxBytes), "", clampPastedMaxBytes); ok {
		t.Fatal("text at the threshold must not clamp")
	}

	text := "HEAD first line\n" + strings.Repeat("middle filler line\n", 400) + "TAIL last line"
	got, ok := clampText(text, "", clampPastedMaxBytes)
	if !ok {
		t.Fatalf("%d-byte text should clamp", len(text))
	}
	if !strings.HasPrefix(got, "HEAD first line\n") {
		t.Errorf("clamp lost the head:\n%.80s", got)
	}
	if !strings.HasSuffix(got, "TAIL last line") {
		t.Errorf("clamp lost the tail:\n...%s", got[len(got)-80:])
	}
	if !strings.Contains(got, "elided; rerun with --full for the full text") {
		t.Errorf("clamp missing the recovery marker:\n%s", got)
	}
	if len(got) >= len(text) {
		t.Errorf("clamp did not shrink the text: %d -> %d bytes", len(text), len(got))
	}

	// A single giant line (a blob with no newlines) still clamps, and the
	// cuts never split a multi-byte rune.
	blob := strings.Repeat("é", 4000) // 8000 bytes, zero newlines
	got, ok = clampText(blob, "", clampPastedMaxBytes)
	if !ok {
		t.Fatal("newline-free blob should clamp")
	}
	if !utf8.ValidString(got) {
		t.Error("clamp split a UTF-8 rune")
	}
}

func TestClampKeepsMatchAcrossCut(t *testing.T) {
	tests := []struct {
		name  string
		query string
		text  string
	}{
		{
			name:  "head cut",
			query: "needle",
			text: strings.Repeat("a", clampHeadBytes-len("needle")/2) +
				"needle" + strings.Repeat("b", clampPastedMaxBytes),
		},
		{
			name:  "tail cut",
			query: "needle",
			text: strings.Repeat("a", clampPastedMaxBytes+clampTailBytes-len("needle")/2) +
				"needle" + strings.Repeat("b", clampTailBytes-len("needle")/2),
		},
		{
			name:  "newlines at cut",
			query: "\n\n\nneedle",
			text: strings.Repeat("a", clampHeadBytes-3) + "\n\n\nneedle" +
				strings.Repeat("b", clampPastedMaxBytes),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := clampText(tt.text, tt.query, clampPastedMaxBytes)
			if !ok {
				t.Fatal("fixture did not exceed the clamp threshold")
			}
			if !strings.Contains(got, tt.query) {
				t.Errorf("clamp split or trimmed the query across its %s", tt.name)
			}
		})
	}
}

func TestClampMax(t *testing.T) {
	assistant := session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant}
	user := session.Entry{Kind: session.KindMessage, Role: session.RoleUser}
	compact := session.Entry{Kind: session.KindCompact}

	if got := clampMax(user); got != clampPastedMaxBytes {
		t.Errorf("user message: got ceiling %d, want %d", got, clampPastedMaxBytes)
	}
	// Assistant turns and compaction summaries are generated prose: the high
	// ceiling, so a mid-sized analysis with tables in its middle renders whole.
	if got := clampMax(assistant); got != clampGeneratedMaxBytes {
		t.Errorf("assistant message: got ceiling %d, want %d", got, clampGeneratedMaxBytes)
	}
	if got := clampMax(compact); got != clampGeneratedMaxBytes {
		t.Errorf("compaction summary: got ceiling %d, want %d", got, clampGeneratedMaxBytes)
	}
}

func TestClampEntries(t *testing.T) {
	bigUser := strings.Repeat("x\n", 3000)     // 6000 bytes, over the pasted ceiling
	proseAsst := strings.Repeat("word ", 1400) // 7000 bytes: over 4KB, under 32KB
	blobAsst := strings.Repeat("y\n", 20000)   // 40000 bytes, over the generated ceiling
	thread := session.Thread{Entries: []session.Entry{
		{Kind: session.KindMessage, Role: session.RoleUser, Text: bigUser},
		{Kind: session.KindMessage, Role: session.RoleAssistant, Text: proseAsst},
		{Kind: session.KindMessage, Role: session.RoleAssistant, Text: blobAsst},
	}}

	got := clampEntries(thread, "")
	if got.Entries[0].Text == bigUser || !strings.Contains(got.Entries[0].Text, "elided") {
		t.Error("oversized user entry was not clamped")
	}
	// The whole point of the role split: a mid-sized assistant analysis, whose
	// tables and conclusions sit in the middle, now renders whole instead of
	// losing its center to a head+tail cut.
	if got.Entries[1].Text != proseAsst {
		t.Error("mid-sized assistant entry was clamped; it should render whole")
	}
	// A pathological assistant blob past the high ceiling still clamps.
	if got.Entries[2].Text == blobAsst || !strings.Contains(got.Entries[2].Text, "elided") {
		t.Error("oversized assistant blob was not clamped")
	}
	if thread.Entries[0].Text != bigUser {
		t.Error("clampEntries mutated the caller's thread")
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

// Each term of a repeated -q keeps its first match, whichever was typed first.
func TestClampKeepsEveryTerm(t *testing.T) {
	noise := strings.Repeat("noise\n", 800)
	tests := []struct{ name, text string }{
		{"head and middle", "ALPHA\n" + noise + "BRAVO\n" + noise},
		{"both in the middle", noise + "ALPHA\n" + noise + "BRAVO\n" + noise},
		{"second across the end of the first's window", strings.Repeat("x", 5000) + "ALPHA" +
			strings.Repeat("x", clampMatchBytes-clampMatchLead-len("ALPHA")-2) + "BRAVO" + strings.Repeat("x", 5000)},
	}
	for _, tt := range tests {
		for _, terms := range [][2]string{{"alpha", "bravo"}, {"bravo", "alpha"}} {
			thread := session.Thread{Or: terms[1:], Entries: []session.Entry{
				{Kind: session.KindMessage, Role: session.RoleUser, Text: tt.text},
			}}
			got := clampEntries(thread, terms[0]).Entries[0].Text
			if !strings.Contains(got, "elided") || !strings.Contains(got, "ALPHA") || !strings.Contains(got, "BRAVO") {
				t.Errorf("%s, -q %s -q %s: want a clamped text with both terms, got:\n%s", tt.name, terms[0], terms[1], got)
			}
		}
	}
}
