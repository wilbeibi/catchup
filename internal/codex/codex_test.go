package codex

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/wilbeibi/catchup/internal/session"
)

// writeRollout creates a rollout file under <root>/sessions/Y/M/D and stamps its
// modification time so recency ordering is deterministic. Names ending in .zst
// are written zstd-compressed, matching Codex's cold rollout format.
func writeRollout(t *testing.T, root, name, body string, mod time.Time) string {
	t.Helper()
	dir := filepath.Join(root, "sessions", "2026", "06", "26")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data := []byte(body)
	if strings.HasSuffix(name, ".zst") {
		var buf bytes.Buffer
		w, err := zstd.NewWriter(&buf)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(data); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		data = buf.Bytes()
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, mod, mod); err != nil {
		t.Fatal(err)
	}
	return path
}

const rolloutOne = `{"timestamp":"2026-06-26T21:31:46.0Z","type":"session_meta","payload":{"id":"sess-1","cwd":"/home/u/src/proj","cli_version":"0.139.0","model_provider":"openai"}}
{"timestamp":"2026-06-26T21:31:50.0Z","type":"response_item","payload":{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions>"}]}}
{"timestamp":"2026-06-26T21:31:52.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /home/u/src/proj\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>"}]}}
{"timestamp":"2026-06-26T21:31:55.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"hello codex"}]}}
{"timestamp":"2026-06-26T21:32:00.0Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test ./...\",\"workdir\":\"/home/u/src/proj\"}","call_id":"call-1"}}
{"timestamp":"2026-06-26T21:32:01.0Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-1","command":["/bin/zsh","-lc","go test ./..."],"status":"failed","exit_code":1,"aggregated_output":"FAIL\tproj\n"}}}
{"timestamp":"2026-06-26T21:32:02.0Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-1","output":"Process exited with code 1\nFAIL\tproj"}}
{"timestamp":"2026-06-26T21:32:03.0Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"CommandExecution","id":"exec-2","command":["/bin/zsh","-lc","ls"],"status":"completed","exit_code":0,"aggregated_output":"tool output\n"}}}
{"timestamp":"2026-06-26T21:32:04.0Z","type":"response_item","payload":{"type":"custom_tool_call","status":"completed","call_id":"call-2","name":"apply_patch","input":"*** Begin Patch\n*** End Patch\n"}}
{"timestamp":"2026-06-26T21:32:04.1Z","type":"response_item","payload":{"type":"web_search_call","status":"completed","action":{"type":"search","query":"codex rollout"}}}
{"timestamp":"2026-06-26T21:32:04.2Z","type":"response_item","payload":{"type":"tool_search_call","call_id":"call-3","status":"completed","execution":"client","arguments":{"query":"github issues","limit":8}}}
{"timestamp":"2026-06-26T21:32:05.0Z","type":"response_item","payload":{"type":"reasoning","summary":[]}}
{"timestamp":"2026-06-26T21:32:08.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi human"}]}}
{"timestamp":"2026-06-26T21:32:10.0Z","type":"event_msg","payload":{"type":"context_compacted"}}
{"timestamp":"2026-06-26T21:32:11.0Z","type":"response_item","payload":{"type":"function_call","name":"request_user_input","arguments":"{\"questions\":[{\"header\":\"Plan\",\"id\":\"plan\",\"question\":\"Which plan?\",\"options\":[{\"label\":\"Small\",\"description\":\"one file\"}]},{\"header\":\"Tests\",\"id\":\"tests\",\"question\":\"Add tests?\",\"options\":[{\"label\":\"No\",\"description\":\"later\"}]}]}","call_id":"call-4"}}
{"timestamp":"2026-06-26T21:32:12.0Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-4","output":"{\"answers\":{\"tests\":{\"answers\":[\"No\"]},\"plan\":{\"answers\":[\"Small\"]}}}"}}
{"timestamp":"2026-06-26T21:32:12.1Z","type":"response_item","payload":{"type":"function_call","name":"request_user_input","arguments":"{\"questions\":[{\"header\":\"Name\",\"id\":\"name\",\"question\":\"Which name?\",\"options\":[]}]}","call_id":"call-5"}}
{"timestamp":"2026-06-26T21:32:12.2Z","type":"response_item","payload":{"type":"function_call_output","call_id":"call-5","output":"{\"answers\":{}}"}}
{"timestamp":"2026-06-26T21:32:13.0Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"msg-1","phase":"final_answer","delivery":"async","content":[{"type":"Text","text":"Ship it today?\n- Yes\n- No"}],"questions":[{"title":"Ship it today?","options":["Yes","No"]}]}}}
{"timestamp":"2026-06-26T21:32:14.0Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"AgentMessage","id":"msg-2","phase":"final_answer","content":[{"type":"Text","text":"hi human"}]}}}
`

func TestReadThread(t *testing.T) {
	root := t.TempDir()
	writeRollout(t, root, "rollout-2026-06-26T21-31-46-sess-1.jsonl", rolloutOne, time.Now())

	p := New()
	roots := session.Roots{Codex: root}
	src, err := p.Resolve(context.Background(), roots, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if src.Ref.SessionID != "sess-1" {
		t.Fatalf("session id = %q, want sess-1", src.Ref.SessionID)
	}
	if src.Metadata["title"] != "proj" || src.Metadata["cwd"] != "/home/u/src/proj" {
		t.Errorf("metadata = %v", src.Metadata)
	}

	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	// developer role, the AGENTS.md injection, tool outputs, and reasoning are
	// all dropped; the typed turns, the calls, the command that exited non-zero,
	// and the compaction marker remain. So do the answers to two questions, each
	// under its own, and questions left open; an item_completed message without
	// one repeats a response_item.
	want := []struct{ kind, role, text string }{
		{session.KindMessage, session.RoleUser, "hello codex"},
		{session.KindToolCall, "", ""},
		{session.KindFailure, session.RoleTool, "FAIL\tproj\nexit status 1"},
		{session.KindToolCall, "", ""},
		{session.KindToolCall, "", ""},
		{session.KindToolCall, "", ""},
		{session.KindMessage, session.RoleAssistant, "hi human"},
		{session.KindCompact, "", ""},
		{session.KindToolCall, "", ""},
		{session.KindMessage, session.RoleAssistant, "Which plan?\nAdd tests?"},
		{session.KindMessage, session.RoleUser, "Which plan?\nSmall\nAdd tests?\nNo"},
		{session.KindToolCall, "", ""},
		{session.KindMessage, session.RoleAssistant, "Which name?"},
		{session.KindMessage, session.RoleAssistant, "Ship it today?\n- Yes\n- No"},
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
	if f := th.Entries[2]; f.Tool != "CommandExecution" || f.Input != `["/bin/zsh","-lc","go test ./..."]` {
		t.Errorf("failure = %+v, want Tool CommandExecution with command argv", f)
	}
	// Each call keeps a name and its input as JSON, however Codex spelled it.
	var calls []string
	for _, e := range th.Entries {
		if e.Kind == session.KindToolCall && e.Tool != "request_user_input" {
			calls = append(calls, e.Tool+" "+e.Input)
		}
	}
	wantCalls := []string{
		`exec_command {"cmd":"go test ./...","workdir":"/home/u/src/proj"}`,
		`apply_patch "*** Begin Patch\n*** End Patch\n"`,
		`web_search_call {"type":"search","query":"codex rollout"}`,
		`tool_search_call {"query":"github issues","limit":8}`,
	}
	if !slices.Equal(calls, wantCalls) {
		t.Errorf("calls = %q, want %q", calls, wantCalls)
	}
	if strings.Contains(th.VisibleText(), "tool output") {
		t.Errorf("successful command leaked into the timeline: %+v", th.Entries)
	}
}

func TestListRecencyAndResolveByID(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-time.Hour)
	writeRollout(t, root, "rollout-old-sess-1.jsonl",
		`{"type":"session_meta","payload":{"id":"sess-1","cwd":"/a/old"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"first"}]}}
`, old)
	writeRollout(t, root, "rollout-new-sess-2.jsonl",
		`{"type":"session_meta","payload":{"id":"sess-2","cwd":"/a/new"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"second"}]}}
`, time.Now())
	// A forked subagent's rollout repeats its parent's session_meta.
	writeRollout(t, root, "rollout-older-sess-3.jsonl",
		`{"type":"session_meta","payload":{"id":"sess-3","forked_from_id":"sess-1","cwd":"/a/old","source":{"subagent":{"thread_spawn":{"parent_thread_id":"sess-1","depth":1}}}}}
{"type":"session_meta","payload":{"id":"sess-1","cwd":"/a/old","source":"cli"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"third"}]}}
`, old.Add(-time.Hour))
	// Codex's own command reviewer is newest, but nobody asked for it.
	writeRollout(t, root, "rollout-newest-sess-4.jsonl",
		`{"type":"session_meta","payload":{"id":"sess-4","cwd":"/a/new","source":{"subagent":{"other":"guardian"}}}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"review this command"}]}}
`, time.Now().Add(time.Minute))

	p := New()
	roots := session.Roots{Codex: root}

	sums, err := p.List(context.Background(), roots, session.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, s := range sums {
		ids = append(ids, s.Ref.SessionID)
	}
	if want := []string{"sess-2", "sess-1", "sess-3"}; !slices.Equal(ids, want) {
		t.Fatalf("listed %q, want %q", ids, want)
	}
	if sums[0].Rank != 1 || sums[0].Ref.SessionID != "sess-2" {
		t.Errorf("newest should rank 1: %+v", sums[0])
	}
	if sums[0].Preview != "second" {
		t.Errorf("preview = %q, want second", sums[0].Preview)
	}

	// Explicit id resolves regardless of recency.
	src, err := p.Resolve(context.Background(), roots, "sess-1")
	if err != nil {
		t.Fatal(err)
	}
	if src.Metadata["cwd"] != "/a/old" {
		t.Errorf("resolved wrong session: %v", src.Metadata)
	}
}

// A user turn can arrive as several stacked envelopes — a plugin catalog, then
// the project-doc preamble — with nothing a person typed anywhere in it. Those
// are context, not conversation, and they seed forks as well as fill listings.
func TestIsInjectedUserText(t *testing.T) {
	injected := []string{
		"<recommended_plugins>\nplugin list\n</recommended_plugins>\n# AGENTS.md instructions\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>",
		"# AGENTS.md instructions for /home/u/src/proj\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>",
		"<system-reminder>context</system-reminder>",
		"<environment_context>cwd</environment_context>\n<skill>a skill</skill>",
		"<external_codex_apps_open_page>{\"page_id\":null}</external_codex_apps_open_page>",
		"<codex_internal_context source=\"goal\">keep going</codex_internal_context>",
		"<turn_aborted>\nThe user interrupted the previous turn on purpose.\n</turn_aborted>",
	}
	for _, s := range injected {
		if !isInjectedUserText(s) {
			t.Errorf("expected injected: %q", s)
		}
	}

	// Anything the person actually wrote keeps the whole turn, envelope and all.
	kept := []string{
		"<skill name=\"mine\">please review this skill</skill>",
		"fix the auth flow",
		"<system-reminder>context</system-reminder>\n\nfix the auth flow",
		"# AGENTS.md instructions\n\nwrite them for me",
		"",
	}
	for _, s := range kept {
		if isInjectedUserText(s) {
			t.Errorf("expected kept: %q", s)
		}
	}
}

// rolloutCompacted exercises the two records Codex writes for one compaction:
// the rollout item carrying the history it handed the model, and the event
// that announces it. Two more compactions follow, keeping a later turn; the
// final pair has no visible entry before it and must remain a distinct seam.
const rolloutCompacted = `{"timestamp":"2026-07-26T21:00:00.0Z","type":"session_meta","payload":{"id":"sess-2","cwd":"/home/u/src/proj","history_base":{"thread_id":"sess-0","end_ordinal_exclusive":40,"end_byte_offset":9000}}}
{"timestamp":"2026-07-26T21:01:00.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"first question"}]}}
{"timestamp":"2026-07-26T21:02:00.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"first answer"}]}}
{"timestamp":"2026-07-26T21:03:00.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"second question"}]}}
{"timestamp":"2026-07-26T21:04:00.0Z","type":"response_item","payload":{"type":"message","role":"assistant","content":[{"type":"output_text","text":"second answer"}]}}
{"timestamp":"2026-07-26T21:05:00.0Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"developer","content":[{"type":"input_text","text":"<permissions>"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /home/u/src/proj\n\n<INSTRUCTIONS>\nbe nice\n</INSTRUCTIONS>"}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"second question"}]},{"type":"compaction","encrypted_content":"opaque"}]}}
{"timestamp":"2026-07-26T21:05:01.0Z","type":"turn_context","payload":{"cwd":"/home/u/src/proj"}}
{"timestamp":"2026-07-26T21:05:01.5Z","type":"token_usage_record","payload":{"thread_id":"sess-2","turn_id":"turn-1","usage":{"input_tokens":1,"output_tokens":1}}}
{"timestamp":"2026-07-26T21:05:02.0Z","type":"event_msg","payload":{"type":"context_compacted"}}
{"timestamp":"2026-07-26T21:06:00.0Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"third question"}]}}
{"timestamp":"2026-07-26T21:07:00.0Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"third question"}]}]}}
{"timestamp":"2026-07-26T21:07:01.0Z","type":"event_msg","payload":{"type":"context_compacted"}}
{"timestamp":"2026-07-26T21:07:02.0Z","type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"third question"}]}]}}
{"timestamp":"2026-07-26T21:07:03.0Z","type":"event_msg","payload":{"type":"context_compacted"}}
{"timestamp":"2026-07-26T21:07:30.0Z","type":"response_item","payload":{"type":"chat_message"}}
{"timestamp":"2026-07-26T21:07:45.0Z","type":"event_msg","payload":{"type":"user_post"}}
{"timestamp":"2026-07-26T21:08:00.0Z","type":"telemetry_probe","payload":{"beacon":1}}
`

func TestReadCompaction(t *testing.T) {
	root := t.TempDir()
	writeRollout(t, root, "rollout-2026-07-26T21-00-00-sess-2.jsonl", rolloutCompacted, time.Now())

	p := New()
	src, err := p.Resolve(context.Background(), session.Roots{Codex: root}, "sess-2")
	if err != nil {
		t.Fatal(err)
	}
	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}

	// The compacted record and the context_compacted event that follows it are
	// one seam, so they fold into one marker. Each record lists everything kept
	// from every window before it, so the last one is the whole truth: only the
	// turn it names is Retained, and the earlier mark is gone.
	want := []struct {
		kind, text string
		retained   bool
	}{
		{session.KindMessage, "first question", false},
		{session.KindMessage, "first answer", false},
		{session.KindMessage, "second question", false},
		{session.KindMessage, "second answer", false},
		{session.KindCompact, "", false},
		{session.KindMessage, "third question", true},
		{session.KindCompact, "", false},
		{session.KindCompact, "", false},
	}
	if len(th.Entries) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(th.Entries), len(want), th.Entries)
	}
	for i, w := range want {
		got := th.Entries[i]
		if got.Kind != w.kind || got.Text != w.text || got.Retained != w.retained {
			t.Errorf("entry %d = {%s %q retained:%v}, want {%s %q retained:%v}",
				i, got.Kind, got.Text, got.Retained, w.kind, w.text, w.retained)
		}
	}

	if len(th.Warnings) != 2 || !strings.Contains(th.Warnings[0], "sess-0") || !strings.Contains(th.Warnings[1], "telemetry_probe") ||
		!strings.Contains(th.Warnings[1], "response_item/chat_message") ||
		!strings.Contains(th.Warnings[1], "event_msg/user_post") || strings.Contains(th.Warnings[1], "token_usage_record") {
		t.Errorf("warnings = %q, want one naming the file with the earlier turns and one naming the unrecognized outer and nested record types", th.Warnings)
	}
}

// A fork or a revert writes only its own turns and names the rollout, and the
// byte in it, that its history continues from. Record shapes are from
// codex-cli 0.180.0. Here a fork continues a reverted session, whose file name
// ends in its own rollout id, and that one continues an archived, cold session.
func TestReadInheritedHistory(t *testing.T) {
	home := t.TempDir()
	user := func(text string) string {
		return `{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + text + `"}]}}` + "\n"
	}
	meta := func(id, base, kept string) string {
		return fmt.Sprintf(`{"type":"session_meta","payload":{"id":%q,"cwd":"/w/%s","history_mode":"paginated","history_base":{"thread_id":%q,"end_ordinal_exclusive":3,"end_byte_offset":%d}}}`+"\n", id, id, base, len(kept))
	}
	first := `{"type":"session_meta","payload":{"id":"first","cwd":"/w/first","history_mode":"paginated"}}` + "\n" + user("one") + user("two")
	second := meta("second", "first", first) + user("three")
	third := meta("third", "roll-2", second) +
		`{"type":"compacted","payload":{"message":"","replacement_history":[{"type":"message","role":"user","content":[{"type":"input_text","text":"two"}]}]}}` + "\n" +
		user("four")

	cold := writeRollout(t, home, "rollout-2026-06-01T10-00-00-first.jsonl.zst", first+user("after the first cut"), time.Now())
	archived := filepath.Join(home, "archived_sessions", filepath.Base(cold))
	if err := os.Mkdir(filepath.Dir(archived), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(cold, archived); err != nil {
		t.Fatal(err)
	}
	writeRollout(t, home, "rollout-2026-06-26T10-00-00-second_roll-2.jsonl", second+user("after the second cut"), time.Now())
	writeRollout(t, home, "rollout-2026-06-26T11-00-00-third.jsonl", third, time.Now())

	check := func(want []string, missing string) {
		t.Helper()
		src, err := New().Resolve(context.Background(), session.Roots{Codex: home}, "third")
		if err != nil {
			t.Fatal(err)
		}
		th, err := New().Read(context.Background(), src)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, e := range th.Entries {
			line := e.Kind + " " + e.Text
			if e.Retained {
				line += " (retained)"
			}
			got = append(got, line)
		}
		if !slices.Equal(got, want) {
			t.Errorf("entries = %q, want %q", got, want)
		}
		if warned := strings.Join(th.Warnings, "\n"); (warned == "") != (missing == "") || !strings.Contains(warned, missing) {
			t.Errorf("warnings = %q, want them to name %q", th.Warnings, missing)
		}
		if th.Source.Ref.SessionID != "third" || th.Source.Metadata["cwd"] != "/w/third" {
			t.Errorf("source = %+v, want the session asked for", th.Source)
		}
	}
	check([]string{"message one", "message two (retained)", "message three", "compact ", "message four"}, "")

	// A damaged ancestor costs its own turns, not the ones written after it,
	// and the reader is told which file is missing.
	if err := os.WriteFile(archived, []byte("not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}
	check([]string{"message three", "compact ", "message four"}, "rollout-*first.jsonl")
}

// failedCommand appends an exit status that appears nowhere in the session file,
// so the raw-bytes prefilter must not be allowed to reject a query that could
// land inside it.
func TestMayDeriveMatch(t *testing.T) {
	undecidable := []string{"exit status 1", "exit status", "status 1", "t status ", "exit", "1"}
	for _, q := range undecidable {
		if !mayDeriveMatch(q) {
			t.Errorf("mayDeriveMatch(%q) = false, want true: a failed command's text can contain this", q)
		}
	}
	decidable := []string{"deploy", "exit statuses", "exit status 1 and then", "rollback"}
	for _, q := range decidable {
		if mayDeriveMatch(q) {
			t.Errorf("mayDeriveMatch(%q) = true, want false: no synthesized text contains this", q)
		}
	}
}

// The listing prefilter reads a session's bytes, but "exit status 1" is written
// during parsing and appears nowhere in the file. This is the case the byte
// prefilter has to defer on rather than reject.
func TestListFindsSynthesizedExitStatus(t *testing.T) {
	root := t.TempDir()
	writeRollout(t, root, "rollout-1.jsonl", rolloutOne, time.Now())
	if strings.Contains(rolloutOne, "exit status 1") {
		t.Fatal("fixture already contains the synthesized text; this test proves nothing")
	}
	got, err := listSessions(root, session.ListOptions{Query: "exit status 1"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("listSessions(-q %q) returned %d sessions, want 1", "exit status 1", len(got))
	}
}

// Codex compresses rollouts idle for 7+ days in place to .jsonl.zst and prefers
// plain .jsonl when both coexist during a transition (codex-rs/rollout/src/compression.rs).
func TestCompressedRollouts(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	zstPath := writeRollout(t, root, "rollout-2026-06-26T21-31-46-sess-1.jsonl.zst", rolloutOne, now.Add(-2*time.Hour))
	writeRollout(t, root, "rollout-2026-06-26T22-00-00-other.jsonl.zst",
		`{"type":"session_meta","payload":{"id":"sess-other","cwd":"/home/u/src/other"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"unrelated work"}]}}
`, now.Add(-time.Hour))

	// Sibling precedence: plain .jsonl wins over .jsonl.zst even if .zst is newer.
	writeRollout(t, root, "rollout-2026-06-26T23-00-00-sess-dup.jsonl",
		`{"type":"session_meta","payload":{"id":"sess-dup","cwd":"/home/u/src/dup"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"plain wins"}]}}
`, now.Add(-10*time.Minute))
	writeRollout(t, root, "rollout-2026-06-26T23-00-00-sess-dup.jsonl.zst",
		`{"type":"session_meta","payload":{"id":"sess-dup","cwd":"/home/u/src/dup"}}
{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"stale compressed"}]}}
`, now)
	// Compression temp files and corrupt .jsonl.zst must not break listing.
	writeRollout(t, root, "rollout-compress-abc.jsonl.zst.tmp", rolloutOne, now)
	badPath := filepath.Join(root, "sessions", "2026", "06", "26", "rollout-2026-06-26T20-00-00-bad.jsonl.zst")
	if err := os.WriteFile(badPath, []byte("not zstd"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Write a >64KiB compressed rollout so the target phrase straddles the 64KiB
	// streaming chunk boundary, and a native title whose query appears nowhere
	// in the compressed body.
	bigPrefix := `{"type":"session_meta","payload":{"id":"sess-big","cwd":"/home/u/src/big"}}` + "\n" +
		`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"`
	pad := strings.Repeat("x", 64*1024-len(bigPrefix)-7) // puts "BOUNDAR" in chunk 1, "Y_NEEDLE" in chunk 2
	writeRollout(t, root, "rollout-2026-06-26T22-30-00-sess-big.jsonl.zst",
		bigPrefix+pad+`BOUNDARY_NEEDLE"}]}}`+"\n",
		now.Add(-30*time.Minute))
	if err := os.WriteFile(filepath.Join(root, "session_index.jsonl"),
		[]byte(`{"id":"sess-other","thread_name":"Renamed Cold Thread"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	p := New()
	roots := session.Roots{Codex: root}
	ctx := context.Background()

	// Resolve by ID (filename hit) and Read of .jsonl.zst.
	src, err := p.Resolve(ctx, roots, "sess-1")
	if err != nil {
		t.Fatalf("Resolve(sess-1) error = %v", err)
	}
	if src.Path != zstPath || src.Metadata["cwd"] != "/home/u/src/proj" {
		t.Fatalf("Resolve(sess-1) = %+v, want path %q and cwd /home/u/src/proj", src, zstPath)
	}
	th, err := p.Read(ctx, src)
	if err != nil {
		t.Fatalf("Read(sess-1) error = %v", err)
	}
	if got := th.VisibleText(); !strings.Contains(got, "hello codex") || !strings.Contains(got, "hi human") {
		t.Fatalf("Read(sess-1) visible text = %q, want hello codex and hi human", got)
	}

	// Resolve by ID when filename does not contain the full ID (fallback scan).
	srcOther, err := p.Resolve(ctx, roots, "sess-other")
	if err != nil || srcOther.Ref.SessionID != "sess-other" {
		t.Fatalf("Resolve(sess-other) = %+v, %v; want sess-other", srcOther, err)
	}

	// List: 4 valid sessions in newest-first order (sess-dup once, plain winning; bad + .tmp skipped).
	all, err := p.List(ctx, roots, session.ListOptions{})
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(all) != 4 {
		t.Fatalf("List() returned %d sessions, want 4: %+v", len(all), all)
	}
	if all[0].Ref.SessionID != "sess-dup" || all[0].Preview != "plain wins" {
		t.Fatalf("List()[0] = %+v, want sess-dup with plain .jsonl content", all[0])
	}

	// List filters (Cwd, Query, Cwd+Query, synthesized exit status, chunk-boundary
	// straddle, native title) must match .jsonl.zst.
	cases := []struct {
		name   string
		opts   session.ListOptions
		wantID string
	}{
		{"cwd", session.ListOptions{Cwd: "/home/u/src/proj"}, "sess-1"},
		{"query", session.ListOptions{Query: "hello codex"}, "sess-1"},
		{"cwd+query", session.ListOptions{Cwd: "/home/u/src/proj", Query: "hi human"}, "sess-1"},
		{"synthesized", session.ListOptions{Query: "exit status 1"}, "sess-1"},
		{"synthesized alternative", session.ListOptions{Query: "absent", Or: []string{"exit status 1"}}, "sess-1"},
		{"chunk-boundary", session.ListOptions{Query: "BOUNDARY_NEEDLE"}, "sess-big"},
		{"native-title", session.ListOptions{Query: "Renamed Cold"}, "sess-other"},
		{"native-title alternative", session.ListOptions{Query: "absent", Or: []string{"Renamed Cold"}}, "sess-other"},
	}
	for _, tc := range cases {
		got, err := p.List(ctx, roots, tc.opts)
		if err != nil {
			t.Fatalf("List(%s) error = %v", tc.name, err)
		}
		if len(got) != 1 || got[0].Ref.SessionID != tc.wantID {
			t.Errorf("List(%s) = %+v, want single match %q", tc.name, got, tc.wantID)
		}
	}

	// Parallel query search preserves newest-first order and honors Limit.
	ordered, err := p.List(ctx, roots, session.ListOptions{Query: "e", Limit: 2})
	if err != nil {
		t.Fatalf("List(ordered) error = %v", err)
	}
	if len(ordered) != 2 || ordered[0].Ref.SessionID != "sess-big" || ordered[1].Ref.SessionID != "sess-other" {
		t.Errorf("List(query=%q, limit=2) = %+v, want [sess-big, sess-other]", "e", ordered)
	}

	// Reading a corrupt .jsonl.zst surfaces a warning rather than failing silently.
	badThread, err := p.Read(ctx, session.Source{Path: badPath})
	if err != nil {
		t.Fatalf("Read(corrupt zst) error = %v", err)
	}
	if len(badThread.Warnings) == 0 {
		t.Errorf("Read(corrupt zst) warnings = empty, want read-stop warning")
	}
}
