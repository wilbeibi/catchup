package grok

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

// Sanitized excerpts from session 01a0be48-8eca-7633-ba5c-f2f58d58a384,
// inspected with grok 1.0.41 (4220f3b224a6) on 2026-09-27. Updates source
// lines: 4,5,6,8,14,20,27,29,33,957,2027,7164,7890,14971,34313,34314.
// The checkpoint is the one referenced on line 2027. The last line is the
// /compact host-turn echo from a grok 1.0.41 headless session run 2026-09-27.
// Text, paths and IDs are replaced; timestamps are renumbered and telemetry
// omitted. Update/content shapes and relative ordering are preserved, including
// promptIndex on real turns and both compaction_meta records around a retained
// user turn. Rows added below for corrupt/unknown input are deliberate mutations.
// These excerpts establish the observed format, not compatibility with every
// Grok version. Listing visibility also follows upstream persistence.rs at
// xai-org/grok-build@f0e3be1100ef5252488e3be8bb0e91cf68d8c305.

//go:embed testdata/updates.jsonl
var acpLog string

//go:embed testdata/checkpoint.json
var checkpoint string

const cwd = "/home/u/src/proj"

func writeSession(t *testing.T, root, group, id string, summary map[string]any, updates string, mod time.Time) string {
	t.Helper()
	dir := filepath.Join(root, "sessions", group, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{updatesFile: updates}
	if summary != nil {
		b, err := json.Marshal(summary)
		if err != nil {
			t.Fatal(err)
		}
		files["summary.json"] = string(b)
	}
	for name, body := range files {
		if body == "" {
			continue
		}
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestRead(t *testing.T) {
	at := func(n int64) time.Time { return time.UnixMilli(n * 1000) }
	// Literal expectations are independent of session.Failure and the parser.
	updates := []session.Entry{
		{Kind: "message", Role: "user", Text: "support grok", Time: at(1), Retained: true},
		{Kind: "message", Role: "assistant", Text: "I will read the log.", Time: at(3)},
		{Kind: "failure", Role: "tool", Tool: "list_dir", Input: `{"target_directory":"redacted"}`, Text: `{"type":"ListDir","NotFound":"redacted"}`, Time: at(7)},
		{Kind: "failure", Role: "tool", Tool: "read_file", Input: `{"target_file":"a.txt","limit":80}`, Text: "read failed", Time: at(8)},
		{Kind: "failure", Role: "tool", Text: "background failed", Time: at(10)},
		{Kind: "compact", Text: "the compaction summary", Time: at(11)},
		{Kind: "message", Role: "user", Text: "finish it", Time: at(13)},
		{Kind: "stop", Reason: "error", Time: at(14)},
		{Kind: "message", Role: "assistant", Text: "all done", Time: at(15)},
	}
	// A second compaction moves the mark to its own last real user turn: the
	// typed /loop, not the interjection after it. Both lines are shaped from
	// grok-build 4247f661 source, not observed in a log: a /loop prompt
	// (xai-grok-shell slash_commands.rs, instruction abbreviated) and a mid-turn
	// interjection (interjection.rs, xai-interjection-core format.rs).
	lines := strings.SplitAfter(acpLog, "\n")
	loop := `{"timestamp":18,"method":"session/update","params":{"sessionId":"fixture-session","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"# /loop -- schedule a recurring prompt\n\n## Input\n5m check CI","_meta":{"displayText":"/loop 5m check CI"}},"_meta":{"modelId":"grok-build","promptIndex":18}},"_meta":{"agentTimestampMs":18000}}}` + "\n"
	interjection := `{"timestamp":19,"method":"session/update","params":{"sessionId":"fixture-session","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"The user sent a message while you were working:\n<user_query>\nalso update the docs\n</user_query>\nMake sure to complete any unfinished tasks from previous turns.","_meta":{"displayText":"also update the docs"}},"_meta":{"modelId":"grok-build","interjection":true}},"_meta":{"agentTimestampMs":19000}}}` + "\n"
	again := slices.Clone(updates)
	again[0].Retained = false
	again = append(again,
		session.Entry{Kind: "message", Role: "user", Text: "/loop 5m check CI", Time: at(18), Retained: true},
		session.Entry{Kind: "message", Role: "user", Text: "also update the docs", Time: at(19)},
		session.Entry{Kind: "compact", Text: "the compaction summary", Time: at(11)})
	unknown := `{"params":{"update":{"sessionUpdate":"future_kind"}}}` + "\n"
	// Both are marked completed (Grok 1.0.116). The command failed; the search found nothing.
	exits := `{"timestamp":20,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"grep","status":"completed","content":[{"type":"content","content":{"type":"text","text":"no matches"}}],"rawOutput":{"type":"GrepSearch","exit_code":1,"match_count":0}}}}
{"timestamp":21,"method":"session/update","params":{"update":{"sessionUpdate":"tool_call_update","toolCallId":"bash","title":"cat gone","status":"completed","content":[{"type":"content","content":{"type":"text","text":"cat: gone"}}],"rawOutput":{"type":"Bash","exit_code":1,"signal":null,"timed_out":false}}}}
`
	// The pre-envelope line upstream still reads (storage/mod.rs tests).
	legacy := `{"sessionId":"s","update":{"sessionUpdate":"user_message_chunk","content":{"type":"text","text":"legacy prompt"}}}`
	for _, tc := range []struct {
		name, updates string
		want          []session.Entry
		warnings      []string
	}{
		{"updates", acpLog, updates, nil},
		{"second compaction", acpLog + loop + interjection + lines[10], again, nil},
		{"timestamp fallback", strings.Replace(acpLog, `"agentTimestampMs":1000`, `"unused":1000`, 1), updates, nil},
		{"duplicate failure", acpLog + lines[7], updates, nil},
		{"torn updates", acpLog + `{"params":`, updates, []string{"malformed record"}},
		{"nonzero exit", acpLog + exits, append(slices.Clone(updates),
			session.Entry{Kind: "failure", Role: "tool", Tool: "cat gone", Text: "cat: gone", Time: at(21)}), nil},
		{"unknown update", acpLog + unknown, updates, []string{"future_kind"}},
		{"legacy envelope", legacy, []session.Entry{{Kind: "message", Role: "user", Text: "legacy prompt"}}, nil},
		{"no transcript", "", nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := writeSession(t, t.TempDir(), "group", "id", nil, tc.updates, time.Now())
			cp := filepath.Join(dir, "compaction_checkpoints")
			if err := os.Mkdir(cp, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cp, "cp1.json"), []byte(checkpoint), 0o644); err != nil {
				t.Fatal(err)
			}
			th, err := New().Read(context.Background(), session.Source{Path: dir})
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(th.Visible(nil).Entries, tc.want) {
				t.Fatalf("entries =\n%+v\nwant\n%+v", th.Visible(nil).Entries, tc.want)
			}
			if tc.name == "updates" && len(th.Visible([]string{session.KindToolCall}).Entries) != len(tc.want)+3 {
				t.Fatalf("with tools =\n%+v", th.Visible([]string{session.KindToolCall}).Entries)
			}
			if len(tc.warnings) == 0 && len(th.Warnings) != 0 {
				t.Fatalf("unexpected warnings: %v", th.Warnings)
			}
			for _, want := range tc.warnings {
				if !strings.Contains(strings.Join(th.Warnings, "\n"), want) {
					t.Errorf("warnings = %v, want %q", th.Warnings, want)
				}
			}
		})
	}
}

func TestReadSourceErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", file} {
		if _, err := New().Read(context.Background(), session.Source{Path: path}); err == nil {
			t.Errorf("read %q: expected an error", path)
		}
	}
}

func TestListAndResolve(t *testing.T) {
	root := t.TempDir()
	roots := session.Roots{Grok: root}
	old, fresh := time.Unix(100, 0), time.Unix(200, 0)
	for _, tc := range []struct {
		id, group, dir, title string
		active                time.Time
		mtime                 time.Time
	}{
		{"new", "%2Fhome%2Fu%2Fsrc%2Fproj", cwd, "grok support", fresh, old},
		{"old", "other-abc123", "/other", "other session", old, fresh},
	} {
		summary := map[string]any{
			"info":            map[string]string{"id": tc.id, "cwd": tc.dir},
			"generated_title": tc.title, "session_summary": "longer summary",
			"current_model_id": "grok-build", "last_active_at": tc.active.Format(time.RFC3339),
		}
		if tc.id == "new" {
			summary["session_kind"], summary["parent_session_id"], summary["forked_at"] = "headless", "parent-0", "2026-11-29T22:26:04Z"
		}
		writeSession(t, root, tc.group, tc.id, summary, acpLog, tc.mtime)
	}
	p := New()
	for _, tc := range []struct {
		name string
		opts session.ListOptions
		ids  []string
	}{
		{"all", session.ListOptions{}, []string{"new", "old"}},
		{"cwd", session.ListOptions{Cwd: "/other"}, []string{"old"}},
		{"limit", session.ListOptions{Limit: 1}, []string{"new"}},
		{"pre-compaction query", session.ListOptions{Query: "read failed"}, []string{"new", "old"}},
		{"post-compaction query", session.ListOptions{Query: "finish it"}, []string{"new", "old"}},
		{"native title query", session.ListOptions{Query: "other session"}, []string{"old"}},
		{"hidden context", session.ListOptions{Query: "reminder_token"}, nil},
		{"reasoning", session.ListOptions{Query: "reasoning-only-token"}, nil},
		{"successful tool output", session.ListOptions{Query: "tool-only-token"}, nil},
		{"tool input hidden", session.ListOptions{Query: `"limit":150`}, nil},
		{"tool input shown", session.ListOptions{Query: `"limit":150`, Show: []string{session.KindToolCall}}, []string{"new", "old"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := p.List(context.Background(), roots, tc.opts)
			if err != nil || len(rows) != len(tc.ids) {
				t.Fatalf("rows = %+v, %v; want ids %v", rows, err, tc.ids)
			}
			for i, row := range rows {
				if row.Ref.SessionID != tc.ids[i] || row.Rank != i+1 || row.Preview != "support grok" {
					t.Errorf("row %d = %+v", i, row)
				}
				if tc.name == "native title query" && (row.Match == nil || row.Match.Kind != "title") {
					t.Errorf("title match = %+v", row.Match)
				}
				src, err := p.Resolve(context.Background(), roots, row.Ref.SessionID)
				if err != nil || src.Ref != row.Ref || src.Metadata["cwd"] != row.Cwd {
					t.Errorf("resolve listed id = %+v, %v", src, err)
				}
			}
		})
	}
	src, err := p.Resolve(context.Background(), roots, "")
	if err != nil || src.Ref.SessionID != "new" || src.Metadata["title"] != "grok support" || src.Metadata["native_title"] != "grok support" || src.Metadata["parent"] != "parent-0" || src.Metadata["relationship"] != "fork" || src.Metadata["model"] != "grok-build" || !src.UpdatedAt.Equal(fresh) {
		t.Fatalf("newest source = %+v, %v", src, err)
	}
	if _, err := p.Resolve(context.Background(), roots, "missing"); err == nil {
		t.Fatal("unknown id resolved")
	}
}

func TestVisibility(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fields map[string]any
		listed bool
	}{
		{"normal", map[string]any{"num_messages": 1}, true},
		{"hidden", map[string]any{"hidden": true, "num_messages": 1}, false},
		{"subagent", map[string]any{"session_kind": "subagent", "num_messages": 1}, false},
		{"subagent resume", map[string]any{"session_kind": "subagent_resume", "num_messages": 1}, false},
		{"explicit visible", map[string]any{"session_kind": "subagent", "hidden": false, "num_messages": 1}, true},
		{"husk", map[string]any{}, false},
		{"titled", map[string]any{"generated_title": "title"}, true},
		{"fork", map[string]any{"session_kind": "fork"}, true},
		{"parent", map[string]any{"parent_session_id": "parent"}, true},
		{"fork timestamp", map[string]any{"forked_at": "2026-07-18T00:00:00Z"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeSession(t, root, "group", "id", tc.fields, acpLog, time.Now())
			p, roots := New(), session.Roots{Grok: root}
			rows, err := p.List(context.Background(), roots, session.ListOptions{})
			if err != nil || (len(rows) == 1) != tc.listed {
				t.Fatalf("rows = %+v, %v; listed = %v", rows, err, tc.listed)
			}
			if _, err := p.Resolve(context.Background(), roots, "id"); err != nil {
				t.Fatalf("explicit id: %v", err)
			}
			_, err = p.Resolve(context.Background(), roots, "")
			if (err == nil) != tc.listed {
				t.Errorf("newest error = %v; listed = %v", err, tc.listed)
			}
		})
	}
}

func TestIndexFallbacks(t *testing.T) {
	for _, tc := range []struct {
		name, title string
		summary     map[string]any
		updates     string
		resolves    bool
	}{
		{"summary title", "summary", map[string]any{"session_summary": "summary", "updated_at": "1970-01-01T00:01:40Z"}, acpLog, true},
		{"cwd title", "proj", map[string]any{"info": map[string]string{"cwd": cwd}, "num_messages": 1}, acpLog, true},
		{"no transcript", "", map[string]any{"num_messages": 1}, "", true},
		{"no summary", "", nil, acpLog, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			writeSession(t, root, "slug-hash", "id", tc.summary, tc.updates, time.Unix(100, 0))
			p, roots := New(), session.Roots{Grok: root}
			src, err := p.Resolve(context.Background(), roots, "id")
			if (err == nil) != tc.resolves {
				t.Fatalf("resolve = %+v, %v", src, err)
			}
			if tc.resolves && (src.Ref.SessionID != "id" || src.Metadata["title"] != tc.title || !src.UpdatedAt.Equal(time.Unix(100, 0))) {
				t.Errorf("source = %+v", src)
			}
			rows, err := p.List(context.Background(), roots, session.ListOptions{})
			if err != nil || (len(rows) == 1) != (tc.resolves && tc.updates != "") {
				t.Errorf("list = %+v, %v", rows, err)
			}
		})
	}
	p, roots := New(), session.Roots{Grok: t.TempDir()}
	if _, err := p.Resolve(context.Background(), roots, ""); err == nil {
		t.Fatal("empty root resolved")
	}
	if rows, err := p.List(context.Background(), roots, session.ListOptions{}); err != nil || len(rows) != 0 {
		t.Fatalf("empty root = %+v, %v", rows, err)
	}
}

// Sanitized shapes from live grok 2.0.7 (11c359439e88, public 1.0.98) [unified]
// sessions 3361a226, a8526e55 (fork), and 5e224adf (husk), inspected 2026-12-01.
var hostBlobs = []string{
	`{"role":"system","content":"You are an AI coding assistant."}`,
	`{"role":"user","content":"<user_info>\nOS Version: darwin\n</user_info>"}`,
	`{"role":"user","content":[{"type":"text","text":"<timestamp>Tue Dec 1</timestamp>\n<user_query>\ncheck host\n</user_query>"}]}`,
	`{"role":"user","content":[{"type":"text","text":"<user_query>A background shell command completed. Inform the user.</user_query>"}]}`,
	`{"role":"assistant","content":[{"type":"reasoning","text":"secret"},{"type":"text","text":"Running checks."},{"type":"tool-call","toolCallId":"c1","toolName":"Shell","args":{"command":"exit 7"}},{"type":"tool-call","toolCallId":"c2","toolName":"Read","args":{"path":"/missing"}},{"type":"tool-call","toolCallId":"c3","toolName":"Shell","args":{"command":"pwd"}}]}`,
	`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c1","toolName":"Shell","result":"exit: 7\nbad_cmd\n"}],"providerOptions":{"cursor":{"highLevelToolCallResult":{"isError":false,"outputDigest":{"failure":{"exitCode":7}}}}}}`,
	`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c2","toolName":"Read","result":"ENOENT: /missing"}],"providerOptions":{"cursor":{"highLevelToolCallResult":{"isError":true}}}}`,
	`{"role":"tool","content":[{"type":"tool-result","toolCallId":"c3","toolName":"Shell","result":"/home/u/src/proj\n"}],"providerOptions":{"cursor":{"highLevelToolCallResult":{"isError":false,"outputDigest":{"exitCode":0}}}}}`,
	`{"role":"assistant","content":[{"type":"text","text":"host done"}]}`,
}

func writeHostSession(t *testing.T, root, id string, meta map[string]any, manifestVer int, msgs []string, keepWAL bool) *sql.DB {
	t.Helper()
	dir := filepath.Join(root, "agent-host", "sessions", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if keepWAL {
		for _, q := range []string{`PRAGMA journal_mode=WAL`, `PRAGMA wal_autocheckpoint=0`} {
			if _, err := db.Exec(q); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, q := range []string{
		`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`CREATE TABLE cursorDiskKV (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	rootHex := emptyRootSHA256
	if len(msgs) > 0 {
		var rootBuf []byte
		for i, m := range msgs {
			bid := make([]byte, 32)
			bid[0] = byte(i + 1)
			if _, err := db.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "agentKv:blob:"+hex.EncodeToString(bid), []byte(m)); err != nil {
				t.Fatal(err)
			}
			rootBuf = append(append(rootBuf, 0x0a, 32), bid...)
		}
		rootHex = strings.Repeat("b", 64)
		if _, err := db.Exec(`INSERT INTO cursorDiskKV VALUES (?, ?)`, "agentKv:blob:"+rootHex, rootBuf); err != nil {
			t.Fatal(err)
		}
	}
	manifest, _ := json.Marshal(map[string]any{"sessionId": id, "origin": "host-native", "createdAtMs": 1000, "migratedBlobCount": 0, "manifestVersion": manifestVer, "latestRootBlobIdHex": rootHex})
	if _, err := db.Exec(`INSERT INTO ItemTable VALUES ('agentHost:sessionManifest', ?), ('agentHost:turnModel', '{"modelId":"grok-4.7"}')`, string(manifest)); err != nil {
		t.Fatal(err)
	}
	if title, _ := meta["projTitle"].(string); title != "" {
		delete(meta, "projTitle")
		proj, _ := json.Marshal(map[string]any{"title": title, "updatedAtMs": 2000})
		if _, err := db.Exec(`INSERT INTO ItemTable VALUES ('agentHost:listingProjection', ?)`, string(proj)); err != nil {
			t.Fatal(err)
		}
	}
	if meta["latestRootBlobIdHex"] == nil {
		meta["latestRootBlobIdHex"] = rootHex
	}
	meta["schemaVersion"], meta["sessionId"], meta["origin"] = 1, id, "host-native"
	rawMeta, _ := json.Marshal(meta)
	if err := os.WriteFile(filepath.Join(dir, "meta.json"), rawMeta, 0o644); err != nil {
		t.Fatal(err)
	}
	if !keepWAL {
		db.Close()
		return nil
	}
	return db
}

func TestAgentHost(t *testing.T) {
	ctx, root := context.Background(), t.TempDir()
	roots := session.Roots{Grok: root}

	// Legacy ACP session at t=2s, live WAL agent-host session at t=3s, fork at t=4s.
	writeSession(t, root, "grp", "legacy", map[string]any{
		"info": map[string]string{"id": "legacy", "cwd": cwd}, "num_messages": 1,
		"last_active_at": time.Unix(2, 0).Format(time.RFC3339),
	}, acpLog, time.Unix(2, 0))

	walDB := writeHostSession(t, root, "host-live", map[string]any{
		"createdAtMs": 1000, "updatedAtMs": 3000, "isArchived": false,
		"workspacePaths": []string{cwd}, "projTitle": "Host title",
	}, 1, hostBlobs, true)
	defer walDB.Close()
	if st, err := os.Stat(filepath.Join(root, "agent-host", "sessions", "host-live", "session.sqlite-wal")); err != nil || st.Size() == 0 {
		t.Fatalf("expected uncheckpointed WAL: %v", err)
	}

	writeHostSession(t, root, "host-fork", map[string]any{
		"createdAtMs": 3500, "updatedAtMs": 4000, "isArchived": false, "workspacePaths": []string{cwd},
	}, 1, hostBlobs[:3], false)
	writeHostSession(t, root, "host-arch", map[string]any{
		"createdAtMs": 5000, "updatedAtMs": 5000, "isArchived": true, "workspacePaths": []string{cwd},
	}, 1, hostBlobs[:3], false)
	writeHostSession(t, root, "host-sub", map[string]any{
		"createdAtMs": 6000, "updatedAtMs": 6000, "isArchived": false, "workspacePaths": []string{cwd},
	}, 1, hostBlobs[:3], false)
	writeHostSession(t, root, "host-husk", map[string]any{
		"createdAtMs": 7000, "isArchived": false, "workspacePaths": []string{cwd},
	}, 1, nil, false)

	daemonDB, err := sql.Open("sqlite", filepath.Join(root, "agent-host", "data.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	defer daemonDB.Close()
	for _, q := range []string{
		`CREATE TABLE ItemTable (key TEXT UNIQUE ON CONFLICT REPLACE, value BLOB)`,
		`INSERT INTO ItemTable VALUES ('agentHostDaemon:execConfig:host-fork', '{"forkedFromSessionId":"host-live"}')`,
		`INSERT INTO ItemTable VALUES ('agentHostDaemon:execConfig:host-sub', '{"parent":{"parentSessionId":"host-live"}}')`,
	} {
		if _, err := daemonDB.Exec(q); err != nil {
			t.Fatal(err)
		}
	}

	p := New()
	rows, err := p.List(ctx, roots, session.ListOptions{Cwd: cwd})
	if err != nil || len(rows) != 3 || rows[0].Ref.SessionID != "host-fork" || rows[1].Ref.SessionID != "host-live" || rows[2].Ref.SessionID != "legacy" {
		t.Fatalf("merged list = %+v, %v", rows, err)
	}
	if rows[0].Parent != "host-live" || rows[0].Relationship != "fork" || rows[0].Title != "proj" {
		t.Errorf("fork summary = %+v", rows[0])
	}

	src, err := p.Resolve(ctx, roots, "host-live")
	if err != nil {
		t.Fatal(err)
	}
	th, err := p.Read(ctx, src)
	if err != nil {
		t.Fatal(err)
	}
	if th.Source.Metadata["title"] != "Host title" || th.Source.Metadata["native_title"] != "Host title" || th.Source.Metadata["model"] != "grok-4.7" {
		t.Errorf("metadata = %+v", th.Source.Metadata)
	}
	wantVisible := []session.Entry{
		{Kind: "message", Role: "user", Text: "check host"},
		{Kind: "message", Role: "assistant", Text: "Running checks."},
		{Kind: "failure", Role: "tool", Tool: "Shell", Input: `{"command":"exit 7"}`, Text: "exit: 7\nbad_cmd\n"},
		{Kind: "failure", Role: "tool", Tool: "Read", Input: `{"path":"/missing"}`, Text: "ENOENT: /missing"},
		{Kind: "message", Role: "assistant", Text: "host done"},
	}
	if !slices.Equal(th.Visible(nil).Entries, wantVisible) {
		t.Fatalf("visible =\n%+v\nwant\n%+v", th.Visible(nil).Entries, wantVisible)
	}
	if len(th.Visible([]string{session.KindToolCall}).Entries) != 8 {
		t.Fatalf("with tools = %+v", th.Visible([]string{session.KindToolCall}).Entries)
	}

	// Tool call inputs stay hidden from -q unless --show tools is set.
	for _, show := range [][]string{nil, {session.KindToolCall}} {
		hits, err := p.List(ctx, roots, session.ListOptions{Query: "pwd", Show: show})
		if err != nil || len(hits) != len(show) {
			t.Errorf("query pwd with show=%v: %+v, %v", show, hits, err)
		}
	}

	// Hidden sessions (archived, subagent, husk) stay out of Resolve(""), but --id resolves them.
	newest, err := p.Resolve(ctx, roots, "")
	if err != nil || newest.Ref.SessionID != "host-fork" || newest.Metadata["native_title"] != "" {
		t.Fatalf("newest = %+v, %v", newest, err)
	}
	sub, err := p.Resolve(ctx, roots, "host-sub")
	if err != nil || sub.Metadata["parent"] != "host-live" || sub.Metadata["relationship"] != "child" {
		t.Fatalf("subagent resolve = %+v, %v", sub, err)
	}
	for _, hiddenID := range []string{"host-arch", "host-husk"} {
		if _, err := p.Resolve(ctx, roots, hiddenID); err != nil {
			t.Errorf("explicit %s failed: %v", hiddenID, err)
		}
	}

	// Future manifest versions and corrupt databases fail loudly rather than
	// returning empty threads or exposing subagent sessions.
	writeHostSession(t, root, "host-v2", map[string]any{"createdAtMs": 1000, "updatedAtMs": 2000, "isArchived": false}, 2, hostBlobs[:3], false)
	v2Src, err := p.Resolve(ctx, roots, "host-v2")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Read(ctx, v2Src); err == nil || !strings.Contains(err.Error(), "manifestVersion 2") {
		t.Fatalf("expected manifestVersion error, got %v", err)
	}
	badDB, err := sql.Open("sqlite", filepath.Join(v2Src.Path, "session.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := badDB.Exec(`UPDATE ItemTable SET value='{' WHERE key='agentHost:sessionManifest'`); err != nil {
		t.Fatal(err)
	}
	badDB.Close()
	if _, err := p.Read(ctx, v2Src); err == nil {
		t.Fatal("malformed manifest read as empty thread")
	}
	if _, err := daemonDB.Exec(`DROP TABLE ItemTable`); err != nil {
		t.Fatal(err)
	}
	if _, err := p.List(ctx, roots, session.ListOptions{Cwd: cwd}); err == nil {
		t.Fatal("unreadable data.sqlite listed subagent sessions")
	}
}
