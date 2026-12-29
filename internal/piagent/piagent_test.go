package piagent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

const transcript = `{"type":"session","version":3,"id":"019f-pi","timestamp":"2026-06-28T02:50:19.365Z","cwd":"/home/u/src/catchup"}
{"type":"model_change","id":"m0","parentId":null,"timestamp":"2026-06-28T02:50:20.204Z","provider":"openrouter","modelId":"anthropic/claude-sonnet-4"}
{"type":"message","id":"m1","parentId":"m0","timestamp":"2026-06-28T02:50:23.414Z","message":{"role":"user","timestamp":1793155823414,"content":[{"type":"text","text":"support pi agent"}]}}
{"type":"message","id":"m2","parentId":"m1","timestamp":"2026-06-28T02:50:26.242Z","message":{"role":"assistant","timestamp":1793155826242,"provider":"anthropic","model":"claude-sonnet-4","content":[{"type":"thinking","thinking":"hidden"},{"type":"toolCall","id":"tc1","name":"read","arguments":{"file":"x"}},{"type":"text","text":"I will inspect the format."}]}}
{"type":"message","id":"m3","parentId":"m2","timestamp":"2026-06-28T02:50:26.266Z","message":{"role":"toolResult","toolCallId":"tc1","toolName":"read","content":[{"type":"text","text":"tool output"}]}}
{"type":"message","id":"m3a","parentId":"m3","timestamp":"2026-06-28T02:50:27.000Z","message":{"role":"assistant","timestamp":1793155827000,"content":[{"type":"toolCall","id":"tc2","name":"bash","arguments":{"command":"go test ./..."}}]}}
{"type":"message","id":"m3b","parentId":"m3a","timestamp":"2026-06-28T02:50:28.000Z","message":{"role":"toolResult","toolCallId":"tc2","toolName":"bash","content":[{"type":"text","text":"FAIL\tproj\n\nCommand exited with code 1"}],"isError":true,"timestamp":1793155828000}}
{"type":"compaction","id":"c1","parentId":"m3b","timestamp":"2026-06-28T02:51:00.000Z","summary":"summary so far","firstKeptEntryId":"m3a"}
{"type":"branch_summary","id":"b0","parentId":"c1","timestamp":"2026-06-28T02:51:00.500Z","fromId":"x0"}
{"type":"session_info","id":"n1","parentId":"b0","timestamp":"2026-06-28T02:51:01.000Z","name":"Pi support"}
{"type":"branch_summary","id":"b1","parentId":"n1","timestamp":"2026-06-28T02:51:01.500Z","fromId":"x1","summary":"tried approach A; abandoned for B"}
{"type":"message","id":"m3c","parentId":"b1","timestamp":"2026-06-28T02:51:01.600Z","message":{"role":"assistant","content":[{"type":"toolCall","id":"tc3","name":"ask_user_question","arguments":{"questions":[{"question":"Which approach?","header":"Approach"}]}}]}}
{"type":"message","id":"m3d","parentId":"m3c","timestamp":"2026-06-28T02:51:01.700Z","message":{"role":"toolResult","toolCallId":"tc3","toolName":"ask_user_question","content":[{"type":"text","text":"User has answered your questions: \"Which approach?\"=\"B\". You can now continue with the user's answers in mind."}],"isError":false}}
{"type":"message","id":"m4","parentId":"m3d","timestamp":"2026-06-28T02:51:02.000Z","message":{"role":"user","content":[{"type":"text","text":"finish it"}]}}
{"type":"message","id":"m4a","parentId":"m4","timestamp":"2026-06-28T02:51:02.100Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"hidden"},{"type":"toolCall","id":"tc4","name":"write","arguments":{"path":"notes.md"}}],"stopReason":"error","errorMessage":"WebSocket closed 1012"}}
{"type":"context_edit","id":"x2","parentId":"m4a","timestamp":"2026-06-28T02:51:02.200Z","targetId":"m4a","replacement":null}
{"type":"usage","id":"u1","parentId":"x2","timestamp":"2026-06-28T02:51:02.300Z","kind":"cache_warm","provider":"anthropic","model":"claude-sonnet-4","usage":{"input":0,"output":0}}
{"type":"message","id":"m4b","parentId":"u1","timestamp":"2026-06-28T02:51:02.400Z","message":{"role":"user","content":[{"type":"text","text":"also the docs"}]}}
{"type":"message","id":"m5","parentId":"m4b","timestamp":"2026-06-28T02:51:03.000Z","message":{"role":"assistant","content":[{"type":"text","text":"done"},{"type":"toolCall","id":"tc5","name":"bash","arguments":{"command":"git pu"}}],"stopReason":"aborted","errorMessage":"This operation was aborted"}}
{"type":"message","id":"m6","parentId":"m5","timestamp":"2026-06-28T02:51:04.000Z","message":{"role":"user","content":[{"type":"text","text":"ship it"}]}}
`

func writeTranscript(t *testing.T, root, dir, name, body string, mod time.Time) {
	t.Helper()
	path := filepath.Join(root, "sessions", dir)
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(path, name)
	if err := os.WriteFile(file, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(file, mod, mod); err != nil {
		t.Fatal(err)
	}
}

func TestReadPiAgentSession(t *testing.T) {
	root := t.TempDir()
	writeTranscript(t, root, "--home-u-src-catchup--", "2026-06-28T02-50-19-365Z_019f-pi.jsonl", transcript, time.Now())

	p := New()
	src, err := p.Resolve(context.Background(), session.Roots{PiAgent: root}, "019f-pi")
	if err != nil {
		t.Fatal(err)
	}
	if src.Ref.Provider != session.ProviderPiAgent || src.Ref.SessionID != "019f-pi" {
		t.Fatalf("source ref = %+v", src.Ref)
	}
	if src.Metadata["title"] != "Pi support" || src.Metadata["cwd"] != "/home/u/src/catchup" {
		t.Fatalf("metadata = %+v", src.Metadata)
	}
	if src.Metadata["model"] != "claude-sonnet-4" || src.Metadata["model_provider"] != "anthropic" {
		t.Fatalf("model metadata = %+v", src.Metadata)
	}

	thread, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	got := []struct {
		kind string
		role string
		text string
	}{}
	for _, e := range thread.Entries {
		got = append(got, struct {
			kind string
			role string
			text string
		}{e.Kind, e.Role, e.Text})
	}
	want := []struct {
		kind string
		role string
		text string
	}{
		{session.KindMessage, session.RoleUser, "support pi agent"},
		{session.KindMessage, session.RoleAssistant, "I will inspect the format."},
		{session.KindToolCall, "", ""},
		// The marker sits at firstKeptEntryId (m3a), not where the record was
		// written: the failed command below it is what pi went on holding.
		{session.KindCompact, "", "summary so far"},
		{session.KindToolCall, "", ""},
		{session.KindFailure, session.RoleTool, "FAIL\tproj\n\nCommand exited with code 1"},
		// b0 has no summary text and must not surface; b1 does and must.
		{session.KindBranch, "", "tried approach A; abandoned for B"},
		{session.KindToolCall, "", ""},
		{session.KindMessage, session.RoleUser, `User has answered your questions: "Which approach?"="B". You can now continue with the user's answers in mind.`},
		{session.KindMessage, session.RoleUser, "finish it"},
		// Neither the failed reply nor the one stopped with Esc ran its call.
		{session.KindStop, "", "WebSocket closed 1012"},
		{session.KindMessage, session.RoleUser, "also the docs"},
		{session.KindMessage, session.RoleAssistant, "done"},
		{session.KindMessage, session.RoleUser, "ship it"},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d entries, want %d: %+v", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("entry %d = %+v, want %+v", i, got[i], want[i])
		}
	}
	if c := thread.Entries[4]; c.Tool != "bash" || c.Input != `{"command":"go test ./..."}` {
		t.Errorf("call = %+v, want Tool bash, Input go test ./...", c)
	}
	if f := thread.Entries[5]; f.Tool != "bash" || f.Input != `{"command":"go test ./..."}` || !f.Time.Equal(time.UnixMilli(1793155828000)) {
		t.Errorf("failure = %+v, want Tool bash, Input go test ./..., the result's own time", f)
	}
	if s := thread.Entries[10]; s.Reason != "error" {
		t.Errorf("stop = %+v, want Reason error", s)
	}
	// "finish it" came before the reply to a tool result, and "also the docs"
	// while pi waited to retry: only "ship it" begins an exchange.
	for i, want := range map[int]bool{9: false, 11: false, 13: true} {
		if e := thread.Entries[i]; e.StartsTurn() != want {
			t.Errorf("entry %d begins an exchange: %v, want %v: %+v", i, !want, want, e)
		}
	}
	if len(thread.Warnings) != 0 {
		t.Errorf("warnings = %q, want none", thread.Warnings)
	}
	for _, e := range thread.Entries {
		if strings.Contains(e.Text, "tool output") || strings.Contains(e.Text, "hidden") {
			t.Fatalf("tool/thinking noise leaked into timeline: %+v", thread.Entries)
		}
	}
}

func TestListPiAgentSessions(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	writeTranscript(t, root, "--home-u-src-catchup--", "2026-06-28T02-50-19-365Z_019f-pi.jsonl", transcript, now)
	writeTranscript(t, root, "--home-u-other--", "2026-06-27T01-00-00-000Z_older.jsonl",
		`{"type":"session","version":3,"id":"older","timestamp":"2026-06-27T01:00:00Z","cwd":"/home/u/other"}
{"type":"message","id":"m1","timestamp":"2026-06-27T01:00:01Z","message":{"role":"user","content":[{"type":"text","text":"unrelated"}]}}
`, now.Add(-time.Hour))
	// Pi lists only what sits directly in a cwd's directory; pi-subagents files
	// its runs deeper.
	writeTranscript(t, root, "--home-u-src-catchup--/run-0", "session.jsonl",
		strings.Replace(transcript, "019f-pi", "child", 1), now.Add(time.Hour))

	p := New()
	sums, err := p.List(context.Background(), session.Roots{PiAgent: root}, session.ListOptions{
		Cwd:   "/home/u/src/catchup",
		Query: "finish",
		Limit: 10,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sums) != 1 || sums[0].Ref.SessionID != "019f-pi" {
		t.Fatalf("summaries = %+v", sums)
	}
	if sums[0].Rank != 1 || sums[0].Preview != "support pi agent" {
		t.Fatalf("summary fields = %+v", sums[0])
	}
	for id, want := range map[string]string{"": "019f-pi", "child": "child"} {
		if src, err := p.Resolve(context.Background(), session.Roots{PiAgent: root}, id); err != nil || src.Ref.SessionID != want {
			t.Errorf("Resolve(%q) = %+v, %v, want %s", id, src.Ref, err, want)
		}
	}
	for _, show := range [][]string{nil, {session.KindToolCall}} {
		hits, err := p.List(context.Background(), session.Roots{PiAgent: root}, session.ListOptions{Query: `"file":"x"`, Show: show})
		if err != nil || len(hits) != len(show) {
			t.Errorf("tool query with show=%v: hits = %+v, %v", show, hits, err)
		}
	}
}

func TestReadFollowsCurrentBranch(t *testing.T) {
	root := t.TempDir()
	body := `{"type":"session","version":3,"id":"branchy","timestamp":"2026-06-28T02:50:19.365Z","cwd":"/home/u/src/catchup"}
{"type":"message","id":"root","parentId":null,"timestamp":"2026-06-28T02:50:20Z","message":{"role":"user","content":"root question"}}
{"type":"message","id":"old","parentId":"root","timestamp":"2026-06-28T02:50:21Z","message":{"role":"assistant","content":[{"type":"text","text":"abandoned answer"}]}}
{"type":"message","id":"new","parentId":"root","timestamp":"2026-06-28T02:50:22Z","message":{"role":"assistant","content":[{"type":"text","text":"current answer"}]}}
`
	writeTranscript(t, root, "--home-u-src-catchup--", "2026-06-28T02-50-19-365Z_branchy.jsonl", body, time.Now())

	src, err := New().Resolve(context.Background(), session.Roots{PiAgent: root}, "branchy")
	if err != nil {
		t.Fatal(err)
	}
	thread, err := New().Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if len(thread.Entries) != 2 {
		t.Fatalf("got %d entries, want current branch only: %+v", len(thread.Entries), thread.Entries)
	}
	if thread.Entries[0].Text != "root question" || thread.Entries[1].Text != "current answer" {
		t.Fatalf("wrong branch rendered: %+v", thread.Entries)
	}
	for _, e := range thread.Entries {
		if strings.Contains(e.Text, "abandoned") {
			t.Fatalf("abandoned branch leaked: %+v", thread.Entries)
		}
	}
}

func TestCompactionSeamFallsBack(t *testing.T) {
	// A firstKeptEntryId naming nothing on this branch (an entry pi wrote on a
	// branch since abandoned) leaves the marker where the record sits.
	body := strings.Replace(transcript, `"firstKeptEntryId":"m3a"`, `"firstKeptEntryId":"gone"`, 1)
	root := t.TempDir()
	writeTranscript(t, root, "proj", "s.jsonl", body, time.Now())

	p := New()
	src, err := p.Resolve(context.Background(), session.Roots{PiAgent: root}, "")
	if err != nil {
		t.Fatal(err)
	}
	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if len(th.Entries) < 6 || th.Entries[5].Kind != session.KindCompact {
		t.Fatalf("marker not at the record's own place: %+v", th.Entries)
	}
}

func TestUnrecognizedRecordType(t *testing.T) {
	body := transcript + `{"type":"tool_budget","id":"z1","parentId":"m5","timestamp":"2026-06-28T02:51:04.000Z"}` + "\n"
	root := t.TempDir()
	writeTranscript(t, root, "proj", "s.jsonl", body, time.Now())

	p := New()
	src, err := p.Resolve(context.Background(), session.Roots{PiAgent: root}, "")
	if err != nil {
		t.Fatal(err)
	}
	th, err := p.Read(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	if len(th.Warnings) != 1 || !strings.Contains(th.Warnings[0], "tool_budget") {
		t.Fatalf("warnings = %q, want one naming the unrecognized record type", th.Warnings)
	}
}
