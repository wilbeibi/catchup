package claude

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

func writeTranscript(t *testing.T, root, project, uuid, body string, mod time.Time) string {
	t.Helper()
	dir := filepath.Join(root, "projects", project)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, uuid+".jsonl")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path
}

const transcript = `{"type":"ai-title","aiTitle":"Wire up catchup","sessionId":"sess-a"}
{"type":"user","sessionId":"sess-a","cwd":"/home/u/src/catchup","gitBranch":"main","timestamp":"2026-06-26T10:00:00Z","isMeta":true,"message":{"role":"user","content":"<command-stdout>injected</command-stdout>"}}
{"type":"user","sessionId":"sess-a","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T10:01:00Z","message":{"role":"user","content":"implement the parser"}}
{"type":"system","subtype":"api_error","sessionId":"sess-a","timestamp":"2026-06-26T10:01:20Z","error":{"message":"Connection error.","isNetworkDown":false},"retryAttempt":1}
{"type":"user","sessionId":"sess-a","isSidechain":true,"timestamp":"2026-06-26T10:01:30Z","message":{"role":"user","content":"subagent noise"}}
{"type":"assistant","sessionId":"sess-a","timestamp":"2026-06-26T10:02:00Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hmm","signature":"x"},{"type":"text","text":"on it"},{"type":"tool_use","id":"tu1","name":"Bash","input":{"command":"go test ./..."}}]}}
{"type":"user","sessionId":"sess-a","timestamp":"2026-06-26T10:02:10Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu1","content":"FAIL\tproj\nexit status 1","is_error":true}]}}
{"type":"assistant","sessionId":"sess-a","timestamp":"2026-06-26T10:02:20Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu2","name":"Read","input":{"file_path":"/x.go"}}]}}
{"type":"user","sessionId":"sess-a","timestamp":"2026-06-26T10:02:30Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu2","content":[{"type":"text","text":"tool output"}]}]}}
{"type":"assistant","sessionId":"sess-a","timestamp":"2026-06-26T10:02:40Z","message":{"role":"assistant","content":[{"type":"tool_use","id":"tu3","name":"AskUserQuestion","input":{"questions":[{"question":"Which parser?","header":"Parser","options":[{"label":"Streaming"},{"label":"Whole file"}]}]}}]}}
{"type":"user","sessionId":"sess-a","timestamp":"2026-06-26T10:02:45Z","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"tu3","content":"Your questions have been answered: \"Which parser?\"=\"Streaming\". You can now continue with these answers in mind."}]}}
{"type":"attachment","sessionId":"sess-a","isSidechain":false,"timestamp":"2026-06-26T10:02:50Z","attachment":{"type":"queued_command","prompt":"keep it small","commandMode":"prompt","origin":{"kind":"human"}}}
{"type":"attachment","sessionId":"sess-a","isSidechain":false,"timestamp":"2026-06-26T10:02:52Z","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"and add a test"}],"commandMode":"prompt","origin":{"kind":"human"}}}
{"type":"attachment","sessionId":"sess-a","isSidechain":false,"timestamp":"2026-06-26T10:02:55Z","attachment":{"type":"queued_command","prompt":"<agent-message from=\"a1\">subagent report</agent-message>","commandMode":"prompt","isMeta":true,"origin":{"kind":"peer","from":"a1"}}}
{"type":"user","sessionId":"sess-a","isCompactSummary":true,"timestamp":"2026-06-26T10:03:00Z","message":{"role":"user","content":"summary so far"}}
`

func TestReadThread(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "-home-u-src-catchup", "sess-a", transcript, time.Now())

	p := New()
	roots := session.Roots{Claude: root}
	src, err := p.Resolve(context.Background(), roots, "sess-a")
	if err != nil {
		t.Fatal(err)
	}
	if src.Metadata["title"] != "Wire up catchup" {
		t.Errorf("title = %q", src.Metadata["title"])
	}
	if src.Metadata["branch"] != "main" {
		t.Errorf("branch = %q", src.Metadata["branch"])
	}

	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	want := []struct{ kind, role, text string }{
		{session.KindMessage, session.RoleUser, "implement the parser"},
		{session.KindMessage, session.RoleAssistant, "on it"}, // thinking dropped; the text leads its call
		{session.KindToolCall, "", ""},
		{session.KindFailure, session.RoleTool, "FAIL\tproj\nexit status 1"},
		{session.KindToolCall, "", ""},
		{session.KindToolCall, "", ""},
		{session.KindMessage, session.RoleUser, `Your questions have been answered: "Which parser?"="Streaming". You can now continue with these answers in mind.`},
		{session.KindMessage, session.RoleUser, "keep it small"}, // typed while the agent worked
		{session.KindMessage, session.RoleUser, "and add a test"},
		{session.KindCompact, "", "summary so far"},
	}
	if len(th.Entries) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(th.Entries), len(want), th.Entries)
	}
	for i, w := range want {
		got := th.Entries[i]
		if got.Kind != w.kind || got.Role != w.role || got.Text != w.text {
			t.Errorf("entry %d = %+v, want %v", i, got, w)
		}
	}
	// The reply and the two remarks belong to the exchange the request began.
	starts := 0
	for _, e := range th.Entries {
		if e.StartsTurn() {
			starts++
		}
	}
	if starts != 1 {
		t.Errorf("%d entries start a turn, want 1: %+v", starts, th.Entries)
	}
	// The call and the failure it met both carry the tool_use's name and input.
	for _, i := range []int{2, 3} {
		if e := th.Entries[i]; e.Tool != "Bash" || e.Input != `{"command":"go test ./..."}` {
			t.Errorf("entry %d = %+v, want Tool Bash with structured command input", i, e)
		}
	}
	// The successful Read never reaches the timeline.
	if strings.Contains(th.VisibleText(), "tool output") {
		t.Errorf("successful tool result leaked into the timeline: %+v", th.Entries)
	}
}

// A session that cd's away keeps the directory it was started in: the records
// below walk into a subdirectory, on to a sibling repo, and back, and the
// first cwd is the one a listing must find it under. The empty cwd ahead of
// them stands for a record that carries the field without a value, and the
// sidechain record after it for a subagent that started elsewhere.
const wanderer = `{"type":"user","sessionId":"sess-w","cwd":"","timestamp":"2026-06-26T10:00:00Z","message":{"role":"user","content":"start here"}}
{"type":"user","sessionId":"sess-w","cwd":"/home/u/src/catchup/internal","isSidechain":true,"timestamp":"2026-06-26T10:00:02Z","message":{"role":"user","content":"subagent task"}}
{"type":"assistant","sessionId":"sess-w","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T10:00:05Z","message":{"role":"assistant","content":[{"type":"text","text":"ok"}]}}
{"type":"user","sessionId":"sess-w","cwd":"/home/u/src/catchup/internal","timestamp":"2026-06-26T10:01:00Z","message":{"role":"user","content":"now the subdirectory"}}
{"type":"user","sessionId":"sess-w","cwd":"/home/u/src/other","timestamp":"2026-06-26T10:02:00Z","message":{"role":"user","content":"now the sibling"}}
{"type":"assistant","sessionId":"sess-w","cwd":"/home/u/src/catchup/internal","timestamp":"2026-06-26T10:03:00Z","message":{"role":"assistant","content":[{"type":"text","text":"back in the subdirectory"}]}}
`

func TestCwdIsWhereTheSessionStarted(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "-home-u-src-catchup", "sess-w", wanderer, time.Now())

	p := New()
	roots := session.Roots{Claude: root}
	src, err := p.Resolve(context.Background(), roots, "sess-w")
	if err != nil {
		t.Fatal(err)
	}
	if got := src.Metadata["cwd"]; got != "/home/u/src/catchup" {
		t.Errorf("cwd = %q, want the directory the session opened in", got)
	}

	// A listing run where the session started finds it; one run from the
	// directory it wandered into does not.
	for dir, want := range map[string]int{
		"/home/u/src/catchup":          1,
		"/home/u/src/catchup/internal": 0,
		"/home/u/src/other":            0,
	} {
		sums, err := p.List(context.Background(), roots, session.ListOptions{Cwd: dir})
		if err != nil {
			t.Fatal(err)
		}
		if len(sums) != want {
			t.Errorf("listing in %s returned %d sessions, want %d", dir, len(sums), want)
		}
	}
}

// The harness files records of its own under role user: a background task's
// report, what a local command printed, reminders. The first three records
// keep the shape Claude Code 2.1.352 writes for a local command such as /model
// (caveat, command, output; seen from 2.1.219), and /review the shape of a
// command that sends a prompt (command, then its isMeta expansion; 2.1.346).
// The rest are synthetic. The ones that keep their text are the reason the rule
// is a name list rather than "starts with a tag" — and why a slash command that
// sends a prompt and a ! bash line, which ask for something, stay on the timeline.
const harnessTranscript = `{"type":"user","isMeta":true,"sessionId":"sess-h","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T09:59:30Z","message":{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a request, and its output goes straight to the user. It's recorded here as context for later messages.</local-command-caveat>"}}
{"type":"user","sessionId":"sess-h","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T09:59:40Z","message":{"role":"user","content":"<command-name>/model</command-name>\n            <command-message>model</command-message>\n            <command-args></command-args>"}}
{"type":"user","sessionId":"sess-h","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T09:59:50Z","message":{"role":"user","content":"<local-command-stdout>Set model to Opus</local-command-stdout>"}}
{"type":"user","sessionId":"sess-h","cwd":"/home/u/src/catchup","timestamp":"2026-06-26T10:00:00Z","message":{"role":"user","content":"land the parser fix"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:00:10Z","message":{"role":"user","content":"<task-notification><task-id>t1</task-id><status>completed</status><result>the agent reported back</result></task-notification>"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:00:20Z","message":{"role":"user","content":"<command-message>review</command-message>\n<command-name>/review</command-name>\n<command-args>the parser branch</command-args>"}}
{"type":"user","isMeta":true,"sessionId":"sess-h","timestamp":"2026-06-26T10:00:30Z","message":{"role":"user","content":[{"type":"text","text":"Review the parser branch and report what is wrong with it."}]}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:00:40Z","message":{"role":"user","content":"<bash-input>ls internal</bash-input>"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:00:50Z","message":{"role":"user","content":"<bash-stdout>claude\nsession</bash-stdout><bash-stderr></bash-stderr>"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:00Z","message":{"role":"user","content":"\n\n  <SYSTEM-REMINDER>mind the budget</SYSTEM-REMINDER>"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:10Z","message":{"role":"user","content":[{"type":"text","text":"<local-command-caveat>the command was run locally</local-command-caveat>"}]}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:20Z","message":{"role":"user","content":"<task-notification><result>cut short"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:30Z","message":{"role":"user","content":"<system-reminder>be brief</system-reminder>\n\nwhy did the build fail?"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:40Z","message":{"role":"user","content":[{"type":"text","text":"<command-name>/mine</command-name> is my own tag, keep it"}]}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:01:50Z","message":{"role":"user","content":"<div>hello</div> why does this not render?"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:02:00Z","message":{"role":"user","content":"<system-reminder-notes>my own notes</system-reminder-notes>"}}
{"type":"user","sessionId":"sess-h","timestamp":"2026-06-26T10:02:10Z","message":{"role":"user","content":"the log shows <task-notification> after every run"}}
{"type":"assistant","sessionId":"sess-h","timestamp":"2026-06-26T10:02:20Z","message":{"role":"assistant","content":[{"type":"text","text":"reading it now"}]}}
`

func TestHarnessWrittenUserRecordsDropped(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "-home-u-src-catchup", "sess-h", harnessTranscript, time.Now())

	p := New()
	roots := session.Roots{Claude: root}
	src, err := p.Resolve(context.Background(), roots, "sess-h")
	if err != nil {
		t.Fatal(err)
	}
	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"land the parser fix",
		// A slash command that sends a prompt and a ! bash line ask for
		// something: the command and its args are the request, so both stay.
		"<command-message>review</command-message>\n<command-name>/review</command-name>\n<command-args>the parser branch</command-args>",
		"<bash-input>ls internal</bash-input>",
		"<bash-stdout>claude\nsession</bash-stdout><bash-stderr></bash-stderr>",
		// A wrapper that never closes is not the harness's spelling: kept.
		"<task-notification><result>cut short",
		"why did the build fail?", // Claude Desktop saves its reminder ahead of the prompt
		"<command-name>/mine</command-name> is my own tag, keep it",
		"<div>hello</div> why does this not render?",
		"<system-reminder-notes>my own notes</system-reminder-notes>",
		"the log shows <task-notification> after every run",
		"reading it now",
	}
	var got []string
	for _, e := range th.Entries {
		got = append(got, e.Text)
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %q", len(got), len(want), got)
	}
	for i, w := range want {
		if got[i] != w {
			t.Errorf("entry %d = %q, want %q", i, got[i], w)
		}
	}
	// A dropped record's text is searchable nowhere: not in a query, not in a row.
	for _, gone := range []string{"the agent reported back", "branch is clean",
		"mind the budget", "run locally"} {
		if strings.Contains(th.VisibleText(), gone) {
			t.Errorf("harness text %q survived into the timeline", gone)
		}
	}
}

// Claude Code writes a recap while the user is away (record shape from 2.1.358).
// It is its own kind, so nobody takes it for a reply. Other system records,
// whatever their content holds, stay off the timeline.
func TestAwaySummaryIsRecap(t *testing.T) {
	const log = `{"type":"user","sessionId":"sess-r","timestamp":"2026-12-20T10:00:00Z","message":{"role":"user","content":"add a login page"}}
{"type":"system","subtype":"away_summary","isMeta":false,"sessionId":"sess-r","timestamp":"2026-12-20T10:05:00Z","content":"Login page (v2) is done. Next: tests. (turn off recaps in /config)"}
{"type":"system","subtype":"away_summary","isMeta":false,"sessionId":"sess-r","timestamp":"2026-12-20T10:06:00Z","content":"Tests pass (all 12)"}
{"type":"system","subtype":"away_summary","isSidechain":true,"sessionId":"sess-r","timestamp":"2026-12-20T10:07:00Z","content":"a subagent's"}
{"type":"system","subtype":"local_command","sessionId":"sess-r","timestamp":"2026-12-20T10:08:00Z","content":42}
{"type":"assistant","sessionId":"sess-r","timestamp":"2026-12-20T10:09:00Z","message":{"role":"assistant","content":"all done"}}
`
	root := t.TempDir()
	writeTranscript(t, root, "-proj", "sess-r", log, time.Now())
	src, err := New().Resolve(context.Background(), session.Roots{Claude: root}, "sess-r")
	if err != nil {
		t.Fatal(err)
	}
	th, err := New().Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range th.Entries {
		got = append(got, e.Kind+": "+e.Text)
	}
	want := []string{
		"message: add a login page",
		"recap: Login page (v2) is done. Next: tests.",
		"recap: Tests pass (all 12)",
		"message: all done",
	}
	if !slices.Equal(got, want) || len(th.Warnings) > 0 {
		t.Errorf("got %q (warnings %q), want %q", got, th.Warnings, want)
	}
}

// The name a session was given outranks the generated one, whichever was written
// last, and a later rename outranks an earlier one. Either kind can be searched.
func TestSessionTitles(t *testing.T) {
	named := transcript + `{"type":"custom-title","customTitle":"First name","sessionId":"sess-b"}
{"type":"custom-title","customTitle":"Parser rewrite","sessionId":"sess-b"}
{"type":"ai-title","aiTitle":"Regenerated title","sessionId":"sess-b"}
`
	root := t.TempDir()
	writeTranscript(t, root, "-proj", "sess-a", transcript, time.Now())
	writeTranscript(t, root, "-proj", "sess-b", named, time.Now())

	for query, want := range map[string]string{
		"wire up catchup":   "sess-a",
		"parser rewrite":    "sess-b",
		"first name":        "",
		"regenerated title": "",
	} {
		sums, err := New().List(context.Background(), session.Roots{Claude: root}, session.ListOptions{Query: query})
		if err != nil {
			t.Fatal(err)
		}
		var got string
		for _, s := range sums {
			got += s.Ref.SessionID
		}
		if got != want {
			t.Errorf("searching %q found %q, want %q", query, got, want)
		}
	}
	th, err := New().Read(context.Background(), session.Source{Path: filepath.Join(root, "projects", "-proj", "sess-b.jsonl")})
	if err != nil {
		t.Fatal(err)
	}
	if got := th.Source.Metadata["title"]; got != "Parser rewrite" || len(th.Warnings) != 0 {
		t.Errorf("title = %q, warnings = %q, want the last given name and none", got, th.Warnings)
	}
}

func TestListSkipsSubagents(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "-proj", "main-1", transcript, time.Now())
	writeTranscript(t, root, filepath.Join("-proj", "subagents"), "sub-1", transcript, time.Now())

	p := New()
	roots := session.Roots{Claude: root}
	if src, err := p.Resolve(context.Background(), roots, "main-1"); err == nil {
		t.Fatalf("filename main-1 resolved a different session %q", src.Ref.SessionID)
	}
	sums, err := p.List(context.Background(), roots, session.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 {
		t.Fatalf("got %d summaries, want 1 (subagents skipped): %+v", len(sums), sums)
	}
	if sums[0].Preview != "implement the parser" {
		t.Errorf("preview = %q", sums[0].Preview)
	}
}
