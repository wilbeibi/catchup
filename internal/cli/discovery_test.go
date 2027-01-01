package cli

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

// Issue #22: selection must preserve the scope and identity seen in discovery.
func TestDiscoveryAcrossDirectories(t *testing.T) {
	roots := codexRoot(t)
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"codex", "--list", "--json"}, false},
		{[]string{"--all-dirs", "-q", "hello", "--json"}, true},
	} {
		out := runWithCwd(t, roots, fxDir("/elsewhere"), tc.args...)
		if strings.Contains(out, "sess-1") != tc.want {
			t.Fatalf("%v: got %s; session present want %v", tc.args, out, tc.want)
		}
	}
	out := runWithCwd(t, roots, fxDir("/elsewhere"), "codex/1", "--all-dirs", "-q", "hello")
	if !strings.Contains(out, "hello from cli test") {
		t.Fatal(out)
	}
	// A newer session the query does not match makes bare rank 1 a different
	// session from searched rank 1, so the search listing must give the id.
	newer := strings.NewReplacer("sess-1", "sess-2", "hello from", "unrelated").Replace(fxBody(rollout))
	path := filepath.Join(roots.Codex, "sessions", "2026", "06", "26", "rollout-sess-2.jsonl")
	if err := os.WriteFile(path, []byte(newer), 0o644); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	if out := runWithCwd(t, roots, fxDir("/elsewhere"), "codex/1", "--all-dirs"); !strings.Contains(out, "unrelated cli test") {
		t.Fatalf("fixture: bare rank 1 is not the newer session: %s", out)
	}
	if out := runWithCwd(t, roots, fxDir("/elsewhere"), "codex", "--all-dirs", "-q", "hello"); !strings.Contains(out, "id: sess-1") {
		t.Fatalf("search listing lacks the matched session's id: %s", out)
	}
	out = runWithCwd(t, roots, fxDir("/elsewhere"), "codex", "--all-dirs", "--list")
	if !strings.Contains(out, fxDir("/home/u/src/proj")) {
		t.Fatalf("directory missing: %s", out)
	}
	// A matching record without an id must never resolve to the newer, unrelated session.
	missing := strings.Replace(fxBody(rollout), `"id":"sess-1",`, "", 1)
	if err := os.WriteFile(filepath.Join(filepath.Dir(path), "rollout-sess-1.jsonl"), []byte(missing), 0o644); err != nil {
		t.Fatal(err)
	}
	withForkRunner(t, func(_ context.Context, src session.Source, _ string, _ io.Reader, _, _ io.Writer) error {
		t.Fatalf("missing id forked %q", src.Ref.SessionID)
		return nil
	})
	if err := Run(context.Background(), []string{"fork", "codex/1", "--all-dirs", "-q", "hello"}, roots, nil, nil, nil, "test", "", nil, io.Discard, io.Discard); err == nil {
		t.Error("selected a session for a match with no id")
	}
	for _, args := range [][]string{{"--all-dirs", "--dir", "."}, {"install-skill", "--all-dirs"}, {"fork", "--into", "codex", "--from", "x", "--all-dirs"}} {
		if _, err := Parse(args); err == nil {
			t.Fatalf("%v should reject conflicting scope", args)
		}
	}

	var outBuf, errBuf bytes.Buffer
	emptyRoots := session.ResolveRoots(func(string) string { return "" }, t.TempDir())
	if err := Run(context.Background(), []string{"--all-dirs"}, emptyRoots, nil, nil, nil, "test", fxDir("/elsewhere"), nil, &outBuf, &errBuf); err == nil || strings.Contains(err.Error(), " in ") {
		t.Errorf("--all-dirs empty error = %v, want no empty dir clause", err)
	}
}

// The native index and database are external-format fixtures, not renderer types.
func TestCodexNativeNamesAndRelationships(t *testing.T) {
	for _, tc := range []struct{ store, origin, relation, label string }{
		{"index", `"forked_from_id":"parent-1"`, "fork", "fork of: parent-1"},
		{"database", `"source":{"subagent":{"thread_spawn":{"parent_thread_id":"parent-1","agent_role":"reviewer"}}}`, "child", "child of: parent-1 (reviewer)"},
		{"legacy_database", `"forked_from_id":"parent-1"`, "fork", "fork of: parent-1"},
	} {
		t.Run(tc.store, func(t *testing.T) {
			roots := codexRoot(t)
			path := filepath.Join(roots.Codex, "session_index.jsonl")
			if err := os.WriteFile(path, []byte("{\"id\":\"sess-1\",\"thread_name\":\"Old label\"}\n{\"id\":\"sess-1\",\"thread_name\":\"Cache investigation\"}\n"), 0600); err != nil {
				t.Fatal(err)
			}
			if tc.store != "index" {
				db, err := sql.Open("sqlite", filepath.Join(roots.Codex, "state_5.sqlite"))
				if err != nil {
					t.Fatal(err)
				}
				queries := []string{"CREATE TABLE threads (id TEXT, title TEXT, name TEXT)", "INSERT INTO threads VALUES ('sess-1','Old label','Cache investigation')"}
				if tc.store == "legacy_database" {
					queries = []string{"CREATE TABLE threads (id TEXT, title TEXT)", "INSERT INTO threads VALUES ('sess-1','Old label')"}
				}
				for _, q := range queries {
					if _, err = db.Exec(q); err != nil {
						t.Fatal(err)
					}
				}
				db.Close()
				if err := func() error {
					if tc.store != "database" {
						return nil
					}
					return os.WriteFile(path, []byte("{\"id\":\"sess-1\",\"thread_name\":\"Stale index\"}\n"), 0600)
				}(); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(roots.Codex, "sessions", "2026", "06", "26", "rollout-sess-1.jsonl")
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			body := strings.Replace(string(b), `"cli_version":"0.1"`, `"cli_version":"0.1",`+tc.origin, 1)
			if err := os.WriteFile(file, []byte(body), 0600); err != nil {
				t.Fatal(err)
			}
			out := run(t, roots, "codex", "-q", "cache investigation", "--json")
			var rows []struct {
				Title, Parent, Relationship string
				Match                       struct{ Kind, Role, Text string }
			}
			if err := json.Unmarshal([]byte(out), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != 1 || rows[0].Title != "Cache investigation" || rows[0].Match.Kind != "title" || rows[0].Match.Role != "" || rows[0].Parent != "parent-1" || rows[0].Relationship != tc.relation {
				t.Fatalf("native metadata: %s", out)
			}
			out = run(t, roots, "codex/1", "-q", "cache investigation")
			if !strings.Contains(out, "hi back") {
				t.Fatalf("title match must read conversation: %s", out)
			}
			out = run(t, roots, "codex", "-q", "cache investigation")
			if !strings.Contains(out, "title: Cache investigation") || !strings.Contains(out, tc.label) {
				t.Fatalf("unlabeled match or relationship: %s", out)
			}
			if out = run(t, roots, "codex", "-q", "Old label", "--json"); strings.TrimSpace(out) != "[]" {
				t.Fatalf("stale title matched: %s", out)
			}
		})
	}
}

func TestAmpLocalDiscoveryAndRead(t *testing.T) {
	roots := session.Roots{Amp: t.TempDir()}
	dir := filepath.Join(roots.Amp, "threads")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	// Shape from Amp's cached thread format; all content is synthetic.
	body := `{"v":7,"id":"T-example","title":"Investigate cache","env":{"initial":{"trees":[{"uri":"file:///project%20one"}]}},"relationships":[{"type":"handoff","role":"child","threadID":"T-parent"}],"messages":[{"role":"system","content":"hidden system"},{"role":"user","content":[{"type":"text","text":"explain eviction"}],"meta":{"sentAt":1771304680667}},{"role":"assistant","content":[{"type":"thinking","thinking":"hidden thought"},{"type":"text","text":"use a bounded cache"},{"type":"tool_use","name":"bash","input":{"command":"hidden command"}}]},{"role":"user","content":[{"type":"tool_result","content":"hidden result"}]}]}`
	if err := os.WriteFile(filepath.Join(dir, "T-example.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	out := runWithCwd(t, roots, "/elsewhere", "--all-dirs", "-q", "Investigate cache", "--json")
	if !strings.Contains(out, "T-example") || !strings.Contains(out, "project one") || !strings.Contains(out, "T-parent") {
		t.Fatal(out)
	}
	out = run(t, roots, "amp", "--id", "T-example", "-q", "bounded", "--json")
	if !strings.Contains(out, "explain eviction") || !strings.Contains(out, "use a bounded cache") || strings.Contains(out, "hidden") {
		t.Fatalf("conversation projection: %s", out)
	}
	p, _ := selectProvider("amp")
	if _, err := p.Resolve(context.Background(), roots, "../T-example"); err == nil {
		t.Fatal("unknown id resolved")
	}
	if _, _, err := forkCommand(session.Source{Ref: session.Ref{Provider: "amp", SessionID: "T-example"}}, ""); err == nil {
		t.Fatal("Amp native resume should be unsupported")
	}
}

// A search that finds nothing says what it left out, on stderr so stdout stays
// the listing. With nothing left out there is nothing to say.
func TestSearchMissNamesItsScope(t *testing.T) {
	roots := codexPairRoot(t)
	cwd := fxDir("/home/u/src/proj")
	const phrase = "one phrase"
	wider := func(scope, query string) string {
		return "searched only " + scope + "; to search everything: catchup --all-dirs -q " + query
	}
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"codex", "-q", "zebra"}, []string{wider("codex sessions in "+cwd, `"zebra"`)}},
		{[]string{"-q", "zebra"}, []string{wider("sessions in "+cwd, `"zebra"`)}},
		{[]string{"codex", "--all-dirs", "-q", "zebra crossing"}, []string{wider("codex sessions", `"zebra crossing"`), phrase}},
		{[]string{"--all-dirs", "-q", "zebra crossing"}, []string{phrase}},
		{[]string{"--all-dirs", "-q", "zebra", "-q", "zebra crossing"}, []string{phrase}},
		{[]string{"--all-dirs", "-q", "zebra"}, nil},
		// The command survives a shell and keeps searching tool calls.
		{[]string{"--show", "tools", "-q", "zebra $HOME"}, []string{"catchup --all-dirs --show tools -q 'zebra $HOME'", phrase}},
		{[]string{"claude", "--list"}, []string{"claude: no sessions in " + cwd + " or anywhere else"}},
		{[]string{"codex", "-q", "parser"}, nil}, // found
	} {
		var out, errOut bytes.Buffer
		if err := Run(context.Background(), tc.args, roots, nil, nil, nil, "test", cwd, nil, &out, &errOut); err != nil {
			t.Fatalf("Run(%v): %v", tc.args, err)
		}
		if got := strings.Count(errOut.String(), "\n"); got != len(tc.want) {
			t.Errorf("Run(%v) stderr has %d lines, want %d:\n%s", tc.args, got, len(tc.want), errOut.String())
		}
		for _, w := range tc.want {
			if !strings.Contains(errOut.String(), w) {
				t.Errorf("Run(%v) stderr = %q, want %q", tc.args, errOut.String(), w)
			}
		}
	}
}
