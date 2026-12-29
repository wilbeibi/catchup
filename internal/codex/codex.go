// Package codex implements session.Provider over Codex CLI history: rollout JSONL
// files (plain .jsonl and zstd-compressed .jsonl.zst) under $CODEX_HOME
// (default ~/.codex).
//
// Format reference, source of truth for RolloutLine/RolloutItem and the record
// payloads — codex-rs/protocol/src/protocol.rs in the Codex repo:
// https://github.com/openai/codex/blob/main/codex-rs/protocol/src/protocol.rs
//
// Cold rollout compression reference — codex-rs/rollout/src/compression.rs
// (observed on codex-cli 0.174.0): Codex compresses rollouts idle for 7+ days
// in place from .jsonl to .jsonl.zst and materializes them back on append; when
// both coexist during a transition, plain .jsonl takes precedence.
//
// A fork or a revert writes only its own turns. Its session_meta.history_base
// names the rollout holding the earlier ones and the byte they end at, counted
// in decoded JSONL — codex-rs/thread-store/src/local/rollout_lineage.rs
// (observed on codex-cli 0.180.0). Read follows it; List shows a session's own
// turns, since a search finds the earlier ones in the session that wrote them.
//
// Useful records: session_meta.payload.{id,cwd,timestamp,cli_version,
// model_provider} for metadata; response_item.payload with type=message and
// role user/assistant, content types input_text and output_text, for the
// timeline; top-level type=compacted and event_msg.payload.type=context_compacted
// as compaction markers — Codex writes both, in that order, for one compaction,
// so the latter is suppressed. The compacted record's replacement_history is
// the context it handed the model afterwards; the turns it names are marked
// Retained so --since-compact can keep them.
//
// A command that exited non-zero becomes a failure entry, read from the
// event_msg.item_completed record whose item.type is CommandExecution
// (exit_code, command, aggregated_output). Codex writes those from cli 0.147
// on; earlier rollouts record the outcome only as prose inside
// function_call_output, which is not a flag, so they yield nothing.
//
// function_call, custom_tool_call, tool_search_call, and web_search_call become
// tool-call entries; see toolCall. A session read from the event_msg fallback
// has none.
//
// Ignored by default: tool outputs, MCP/tool events, patches, token counts, rate
// limits, memory citations, encrypted reasoning, turn_context, base instructions, and
// developer-role messages. event_msg.agent_message is a fallback only when
// canonical response_item messages are absent.
package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"

	"github.com/wilbeibi/catchup/internal/session"
)

// Provider reads Codex rollout files.
type Provider struct{}

// New returns a Codex provider.
func New() *Provider { return &Provider{} }

var _ session.Provider = (*Provider)(nil)

func (p *Provider) Resolve(ctx context.Context, roots session.Roots, id string) (src session.Source, err error) {
	defer func() {
		if err == nil {
			enrich(&src, nativeTitles(roots.Codex))
		}
	}()
	files, err := sessionFiles(roots.Codex)
	if err != nil {
		return session.Source{}, err
	}
	if len(files) == 0 {
		return session.Source{}, fmt.Errorf("codex: no sessions found under %s", roots.Codex)
	}
	if id == "" {
		return readMeta(files[0], nil) // files are newest-first
	}
	// The session id is embedded in the rollout filename, so use that as a cheap
	// prefilter, then confirm against the parsed session_meta.
	if src, ok := findByID(files, id, true); ok {
		return src, nil
	}
	if src, ok := findByID(files, id, false); ok {
		return src, nil
	}
	return session.Source{}, fmt.Errorf("codex: no session with id %q", id)
}

func (p *Provider) Read(ctx context.Context, src session.Source) (session.Thread, error) {
	if src.Path == "" {
		return session.Thread{}, errors.New("codex: source has no path")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return session.Thread{}, err
	}
	fi := fileInfo{path: src.Path, mod: info.ModTime()}
	rollouts, closeAll, err := openHistory(fi.path)
	defer closeAll()
	if err != nil {
		return session.Thread{}, err
	}
	t := parseThread(fi, rollouts...)
	// parseThread described the oldest rollout, which can belong to another session.
	if t.Source, err = readMeta(fi, nil); err != nil {
		return t, err
	}
	for k, v := range src.Metadata {
		t.Source.Metadata[k] = v
	}
	return t, nil
}

func (p *Provider) List(ctx context.Context, roots session.Roots, opts session.ListOptions) ([]session.Summary, error) {
	return listSessions(roots.Codex, opts)
}

// --- file enumeration -------------------------------------------------------

type fileInfo struct {
	path string
	mod  time.Time
}

// sessionFiles returns every rollout file under <root>/sessions, newest first.
func sessionFiles(root string) ([]fileInfo, error) {
	return rolloutFiles(filepath.Join(root, "sessions"))
}

// rolloutFiles returns every rollout file under dir, newest first.
// Plain .jsonl wins when its .jsonl.zst sibling is also present.
func rolloutFiles(dir string) ([]fileInfo, error) {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var files []fileInfo
	seen := map[string]int{} // canonical .jsonl path -> index in files
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil // tolerate unreadable entries; just skip them
		}
		plain := strings.TrimSuffix(p, ".zst")
		if !strings.HasSuffix(plain, ".jsonl") {
			return nil
		}
		compressed := len(plain) != len(p)
		if i, ok := seen[plain]; ok {
			if compressed {
				return nil
			}
			if info, e := d.Info(); e == nil {
				files[i] = fileInfo{path: p, mod: info.ModTime()}
			}
			return nil
		}
		if info, e := d.Info(); e == nil {
			seen[plain] = len(files)
			files = append(files, fileInfo{path: p, mod: info.ModTime()})
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	return files, err
}

func isCompressed(path string) bool {
	return strings.HasSuffix(path, ".jsonl.zst")
}

func findByID(files []fileInfo, id string, requireNameHit bool) (session.Source, bool) {
	var zdec *zstd.Decoder
	defer func() {
		if zdec != nil {
			zdec.Close()
		}
	}()
	for _, fi := range files {
		if requireNameHit && !strings.Contains(filepath.Base(fi.path), id) {
			continue
		}
		if isCompressed(fi.path) && zdec == nil {
			zdec, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		}
		src, err := readMeta(fi, zdec)
		if err == nil && src.Ref.SessionID == id {
			return src, true
		}
	}
	return session.Source{}, false
}

// --- listing ----------------------------------------------------------------

// listSessions walks files newest-first and collects up to limit summaries.
// When cwd is set, only sessions whose working directory matches exactly are
// included. Keyword searches scan concurrently with a bounded worker pool
// (matching Codex's own compressed search) while preserving newest-first order.
func listSessions(root string, opts session.ListOptions) ([]session.Summary, error) {
	files, err := sessionFiles(root)
	if err != nil {
		return nil, err
	}
	titles := nativeTitles(root)
	limit := opts.EffectiveLimit()
	out := make([]session.Summary, 0, limit)

	var titleHits map[string]bool
	if opts.Query != "" {
		for id, title := range titles {
			if start, _ := session.IndexFold(title, opts.Query); start >= 0 {
				if titleHits == nil {
					titleHits = map[string]bool{}
				}
				titleHits[id] = true
			}
		}
	}

	workers := min(runtime.GOMAXPROCS(0), 4, len(files))
	if opts.Query != "" && workers > 1 {
		out = listParallel(files, opts, titles, titleHits, limit, workers)
	} else {
		var zdec *zstd.Decoder
		defer func() {
			if zdec != nil {
				zdec.Close()
			}
		}()
		var buf []byte
		if opts.Query != "" {
			buf = make([]byte, streamBufSize(opts.Query))
		}
		for _, fi := range files {
			if len(out) >= limit {
				break
			}
			if isCompressed(fi.path) && zdec == nil {
				zdec, _ = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			}
			if sum, ok := evalFile(fi, opts, titles, titleHits, zdec, buf); ok {
				out = append(out, sum)
			}
		}
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

// listParallel evaluates files across workers while delivering matches in
// original newest-first order and stopping early once limit matches are found.
func listParallel(files []fileInfo, opts session.ListOptions, titles map[string]string, titleHits map[string]bool, limit, workers int) []session.Summary {
	type result struct {
		sum session.Summary
		ok  bool
	}
	type job struct {
		fi fileInfo
		ch chan result
	}

	in := make(chan job, workers*4)
	ordered := make(chan (<-chan result), workers*4)
	done := make(chan struct{})

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			zdec, _ := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
			if zdec != nil {
				defer zdec.Close()
			}
			buf := make([]byte, streamBufSize(opts.Query))
			for j := range in {
				sum, ok := evalFile(j.fi, opts, titles, titleHits, zdec, buf)
				j.ch <- result{sum: sum, ok: ok}
			}
		}()
	}

	go func() {
		defer close(in)
		defer close(ordered)
		for _, fi := range files {
			ch := make(chan result, 1)
			select {
			case <-done:
				return
			case in <- job{fi: fi, ch: ch}:
			}
			select {
			case <-done:
				return
			case ordered <- ch:
			}
		}
	}()

	out := make([]session.Summary, 0, limit)
	for ch := range ordered {
		if res := <-ch; res.ok {
			out = append(out, res.sum)
			if len(out) >= limit {
				break
			}
		}
	}
	close(done)
	for range ordered {
	}
	wg.Wait()
	return out
}

func evalFile(fi fileInfo, opts session.ListOptions, titles map[string]string, titleHits map[string]bool, zdec *zstd.Decoder, buf []byte) (session.Summary, bool) {
	compressed := isCompressed(fi.path)
	var meta session.Source
	haveMeta := false
	if opts.Cwd != "" && compressed {
		// Decode only the first line (session_meta) so non-matching directories
		// skip decompressing the rest of cold .jsonl.zst files.
		var err error
		meta, err = readMeta(fi, zdec)
		if err != nil || !opts.MatchesCwd(meta.Metadata["cwd"]) {
			return session.Summary{}, false
		}
		haveMeta = true
	}

	var t session.Thread
	if !compressed && (opts.Query != "" || opts.Cwd != "") {
		raw, err := os.ReadFile(fi.path)
		if err != nil || !opts.MayMatchCwd(raw) {
			return session.Summary{}, false
		}
		if !opts.MayMatchQuery(raw) && !mayDeriveMatch(opts.Query) {
			if len(titleHits) == 0 {
				return session.Summary{}, false
			}
			src := parseMeta(fi, bytes.NewReader(raw))
			if !titleHits[src.Ref.SessionID] {
				return session.Summary{}, false
			}
		}
		t = parseThread(fi, bytes.NewReader(raw))
	} else {
		if compressed && opts.Query != "" && !mayDeriveMatch(opts.Query) {
			if !streamMayMatchQuery(fi.path, opts, zdec, buf) {
				if len(titleHits) == 0 {
					return session.Summary{}, false
				}
				if !haveMeta {
					var err error
					meta, err = readMeta(fi, zdec)
					if err != nil {
						return session.Summary{}, false
					}
				}
				if !titleHits[meta.Ref.SessionID] {
					return session.Summary{}, false
				}
			}
		}
		var err error
		t, err = readThread(fi, zdec)
		if err != nil {
			return session.Summary{}, false
		}
	}

	if t.Source.Metadata["relationship"] == "internal" || !opts.Listable(&t) {
		return session.Summary{}, false
	}
	enrich(&t.Source, titles)
	if !opts.Matches(t) {
		return session.Summary{}, false
	}
	return opts.Summarize(t), true
}

func streamBufSize(query string) int {
	overlap := max(len(query)-1, 5)
	return max(64*1024, 2*overlap)
}

// streamMayMatchQuery scans a .jsonl.zst stream in fixed-size overlapping
// chunks and returns true on the first chunk that may match opts.Query, keeping
// memory bounded and stopping early on a hit. Overlap covers both the query
// length and 6-byte \uXXXX JSON escapes straddling a chunk boundary.
func streamMayMatchQuery(path string, opts session.ListOptions, zdec *zstd.Decoder, buf []byte) bool {
	r, closeFn, err := openRollout(path, zdec)
	if err != nil {
		return false
	}
	defer closeFn()

	overlap := max(len(opts.Query)-1, 5)
	if len(buf) < overlap+1 {
		buf = make([]byte, streamBufSize(opts.Query))
	}
	carry := 0
	for {
		n, rerr := r.Read(buf[carry:])
		if n > 0 {
			window := buf[:carry+n]
			if opts.MayMatchQuery(window) {
				return true
			}
			if len(window) > overlap {
				copy(buf, window[len(window)-overlap:])
				carry = overlap
			} else {
				carry = len(window)
			}
		}
		if rerr == io.EOF {
			return false
		}
		if rerr != nil {
			return true // corrupt stream: defer to streaming readThread for prefix recovery
		}
	}
}

// --- parsing ----------------------------------------------------------------

type codexLine struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type codexMeta struct {
	ForkedFrom    string          `json:"forked_from_id"`
	AgentRole     string          `json:"agent_role"`
	AgentNickname string          `json:"agent_nickname"`
	Source        json.RawMessage `json:"source"`
	ID            string          `json:"id"`
	Cwd           string          `json:"cwd"`
	CliVersion    string          `json:"cli_version"`
	ModelProvider string          `json:"model_provider"`
	HistoryBase   struct {
		RolloutID string `json:"thread_id"` // ends a rollout's file name; not always a session id
		End       int64  `json:"end_byte_offset"`
	} `json:"history_base"`
}

type codexMessage struct {
	Role    string `json:"role"`
	Content []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	} `json:"content"`
}

// codexCompaction is the payload of a top-level compacted record: the history
// Codex gave the model in place of the session so far. Items are ordinary
// message items plus one opaque encrypted item holding the model's summary.
type codexCompaction struct {
	Message            string             `json:"message"`
	ReplacementHistory []codexReplacement `json:"replacement_history"`
}

type codexReplacement struct {
	Type string `json:"type"`
	codexMessage
}

type codexEvent struct {
	Message string `json:"message"`
	Text    string `json:"text"`
}

// openRollout returns an uncompressed JSONL reader for path and a closer.
// When dec is non-nil it is reused for .jsonl.zst files; otherwise a
// single-threaded decoder is opened so early stops (readMeta) do not decode
// ahead in background goroutines.
func openRollout(path string, dec *zstd.Decoder) (io.Reader, func(), error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	if !isCompressed(path) {
		return f, func() { f.Close() }, nil
	}
	if dec != nil {
		if err := dec.Reset(f); err != nil {
			f.Close()
			return nil, nil, err
		}
		return dec, func() {
			_ = dec.Reset(nil)
			f.Close()
		}, nil
	}
	zr, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1))
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return zr, func() {
		zr.Close()
		f.Close()
	}, nil
}

// openHistory opens path and the rollouts its history continues from, oldest
// first. It stops at one it cannot find or open; the oldest rollout it returns
// then still names that one, which is what parseThread warns about.
func openHistory(path string) (rollouts []io.Reader, closeAll func(), err error) {
	var closers []func()
	closeAll = func() {
		for _, c := range closers {
			c()
		}
	}
	home := filepath.Join(filepath.Dir(path), "..", "..", "..", "..") // path is sessions/YYYY/MM/DD/<file>
	var end int64
	for seen := map[string]bool{}; path != "" && !seen[path]; {
		seen[path] = true
		r, closeFn, err := openRollout(path, nil)
		if err != nil {
			if rollouts == nil {
				return nil, closeAll, err
			}
			break
		}
		closers = append(closers, closeFn)
		var head bytes.Buffer // what decodeMeta consumed, to be read again
		m, _ := decodeMeta(io.TeeReader(r, &head))
		r = io.MultiReader(&head, r)
		if rollouts != nil {
			r = io.LimitReader(r, end)
		}
		rollouts = append(rollouts, r)
		path, end = findRollout(home, m.HistoryBase.RolloutID), m.HistoryBase.End
	}
	slices.Reverse(rollouts)
	return rollouts, closeAll, nil
}

// findRollout returns the file a rollout id names, archived or not, or "".
func findRollout(home, id string) string {
	if id == "" {
		return ""
	}
	for _, dir := range []string{"sessions", "archived_sessions"} {
		files, _ := rolloutFiles(filepath.Join(home, dir))
		for _, fi := range files {
			if strings.HasSuffix(strings.TrimSuffix(fi.path, ".zst"), id+".jsonl") {
				return fi.path
			}
		}
	}
	return ""
}

// readMeta reads only the session_meta (first record) and returns a located
// Source without parsing the timeline.
func readMeta(fi fileInfo, dec *zstd.Decoder) (session.Source, error) {
	r, closeFn, err := openRollout(fi.path, dec)
	if err != nil {
		return session.Source{}, err
	}
	defer closeFn()
	return parseMeta(fi, r), nil
}

func parseMeta(fi fileInfo, r io.Reader) session.Source {
	src := newSource(fi)
	if m, ok := decodeMeta(r); ok {
		applyMeta(&src, m)
	}
	return src
}

func decodeMeta(r io.Reader) (m codexMeta, ok bool) {
	dec := json.NewDecoder(r)
	for dec.More() {
		var line codexLine
		if dec.Decode(&line) != nil {
			break
		}
		if line.Type == "session_meta" {
			ok = json.Unmarshal(line.Payload, &m) == nil
			return m, ok
		}
	}
	return m, false
}

func readThread(fi fileInfo, dec *zstd.Decoder) (session.Thread, error) {
	r, closeFn, err := openRollout(fi.path, dec)
	if err != nil {
		return session.Thread{}, err
	}
	defer closeFn()
	return parseThread(fi, r), nil
}

// parseThread reads rollouts, oldest first, as one session. Damage in one ends
// only that one, so it cannot cost the turns written after it.
func parseThread(fi fileInfo, rollouts ...io.Reader) session.Thread {
	src := newSource(fi)
	var entries, fallback []session.Entry
	var warnings []string
	var unknown session.UnknownTypes
	pendingCompactEvents := 0
	haveMeta, haveMessage := false, false
	asked := map[string]codexQuestions{} // by call id

	// Decode to io.EOF rather than loop on More: the encoding/json of Go 1.26
	// returns false from More on a read error, such as a corrupt .zst, so the
	// failure would pass for a clean end of input.
	dec := json.NewDecoder(rollouts[0])
	for {
		var line codexLine
		if err := dec.Decode(&line); err != nil {
			if err != io.EOF {
				warnings = append(warnings, session.ReadStopWarning(err))
			}
			if rollouts = rollouts[1:]; len(rollouts) == 0 {
				break
			}
			dec = json.NewDecoder(rollouts[0])
			continue
		}
		ts := session.ParseTime(line.Timestamp)

		switch line.Type {
		case "session_meta":
			var m codexMeta
			// A forked subagent's rollout repeats its parent's meta after its own.
			if !haveMeta && json.Unmarshal(line.Payload, &m) == nil {
				haveMeta = true
				applyMeta(&src, m)
				if id := m.HistoryBase.RolloutID; id != "" {
					warnings = append(warnings, "earlier turns are missing: Codex keeps them in another file, rollout-*"+id+".jsonl*")
				}
			}

		case "compacted":
			marker, kept := compaction(line.Payload, ts)
			entries = append(entries, marker)
			pendingCompactEvents++
			markRetained(entries, kept)

		case "response_item":
			ptype := payloadType(line.Payload)
			switch ptype {
			case "message":
				var m codexMessage
				if json.Unmarshal(line.Payload, &m) != nil {
					continue
				}
				role := normalizeRole(m.Role)
				if role == "" {
					continue // developer/system/tool roles are dropped
				}
				text := joinContent(m)
				if text == "" {
					continue
				}
				if role == session.RoleUser && isInjectedUserText(text) {
					continue // environment/project-doc injection, not a typed turn
				}
				entries = append(entries, session.Entry{Kind: session.KindMessage, Role: role, Text: text, Time: ts})
				haveMessage = true
			case "custom_tool_call", "function_call", "tool_search_call", "web_search_call":
				entries = append(entries, toolCall(line.Payload, ts))
				entries = append(entries, question(asked, line.Payload, ts)...)
			case "function_call_output":
				entries = append(entries, question(asked, line.Payload, ts)...)
			case "additional_tools", "agent_message", "configuration_update", "custom_tool_call_output", "reasoning", "tool_search_output":
				// Model scratch work, settings, and tool plumbing represented elsewhere.
			default:
				unknown.Add("response_item/" + ptype)
			}

		case "event_msg":
			ptype := payloadType(line.Payload)
			switch ptype {
			case "context_compacted":
				if pendingCompactEvents > 0 {
					pendingCompactEvents--
				} else {
					entries = append(entries, session.Entry{Kind: session.KindCompact, Time: ts})
				}
			case "user_message":
				if e := decodeEvent(line.Payload); e != "" {
					fallback = append(fallback, session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: e, Time: ts})
				}
			case "agent_message":
				if e := decodeEvent(line.Payload); e != "" {
					fallback = append(fallback, session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: e, Time: ts})
				}
			case "item_completed":
				if e, ok := failedCommand(line.Payload, ts); ok {
					entries = append(entries, e)
				}
				entries = append(entries, question(asked, line.Payload, ts)...)
			case "agent_reasoning", "entered_review_mode", "exec_command_end", "exited_review_mode", "image_generation_end",
				"mcp_tool_call_end", "patch_apply_end", "sub_agent_activity", "task_complete", "task_started",
				"thread_rolled_back", "thread_settings_applied", "token_count", "turn_aborted", "web_search_end":
				// UI state, progress, and duplicate projections of response items.
			default:
				unknown.Add("event_msg/" + ptype)
			}

		case "turn_context", "world_state", "inter_agent_communication_metadata", "token_usage_record":
			// Per-turn settings, the workspace snapshot, sub-agent routing, and token accounting:
			// written beside the conversation, never part of it.

		default:
			unknown.Add(line.Type)
		}
	}

	if !haveMessage {
		entries = fallback // older sessions only recorded event_msg messages
	}
	return session.Thread{Source: src, Entries: entries, Warnings: unknown.AppendTo(warnings)}
}

// compaction reads a rollout compaction record: the summary Codex kept, and
// the history it handed the model in place of everything before the seam. The
// summary field is there but has always been empty in practice — the model's
// own recap travels inside the encrypted item that closes the replacement
// history — so those replaced turns are the only readable account of what
// survived, which is why they are worth recovering.
func compaction(raw json.RawMessage, ts time.Time) (session.Entry, []session.Entry) {
	var c codexCompaction
	if json.Unmarshal(raw, &c) != nil {
		return session.Entry{Kind: session.KindCompact, Time: ts}, nil
	}
	var kept []session.Entry
	for _, item := range c.ReplacementHistory {
		if item.Type != "message" {
			continue // the encrypted compaction item, and anything new
		}
		role := normalizeRole(item.Role)
		if role == "" {
			continue // developer-role scaffolding, as on the timeline itself
		}
		text := joinContent(item.codexMessage)
		if text == "" || (role == session.RoleUser && isInjectedUserText(text)) {
			continue
		}
		kept = append(kept, session.Entry{Kind: session.KindMessage, Role: role, Text: text})
	}
	return session.Entry{Kind: session.KindCompact, Text: c.Message, Time: ts}, kept
}

// markRetained flags the entries a compaction handed back to the model, so
// --since-compact keeps them. The replacement history repeats them verbatim
// and in order, so one forward walk pairs them off; a repeat that matches
// nothing is skipped rather than resynchronizing onto the wrong turn. Marks
// from an earlier compaction are cleared first: each record lists everything
// kept from every window before it, so the last one is the whole truth.
func markRetained(entries []session.Entry, kept []session.Entry) {
	for i := range entries {
		entries[i].Retained = false
	}
	at := 0
	for _, k := range kept {
		for i := at; i < len(entries); i++ {
			e := entries[i]
			if e.Kind == session.KindMessage && e.Role == k.Role && e.Text == k.Text {
				entries[i].Retained = true
				at = i + 1
				break
			}
		}
	}
}

func newSource(fi fileInfo) session.Source {
	return session.Source{
		Ref:       session.Ref{Provider: session.ProviderCodex},
		Path:      fi.path,
		UpdatedAt: fi.mod,
		Metadata:  map[string]string{},
	}
}

func applyMeta(src *session.Source, m codexMeta) {
	if m.ForkedFrom != "" {
		src.Metadata["parent"], src.Metadata["relationship"] = m.ForkedFrom, "fork"
	}
	if m.AgentRole != "" {
		src.Metadata["agent_role"] = m.AgentRole
	}
	if m.AgentNickname != "" {
		src.Metadata["agent_nickname"] = m.AgentNickname
	}
	var origin struct {
		Subagent struct {
			ThreadSpawn struct {
				Parent string `json:"parent_thread_id"`
				Role   string `json:"agent_role"`
			} `json:"thread_spawn"`
		} `json:"subagent"`
	}
	if json.Unmarshal(m.Source, &origin) == nil && origin.Subagent.ThreadSpawn.Parent != "" {
		src.Metadata["parent"], src.Metadata["relationship"] = origin.Subagent.ThreadSpawn.Parent, "child"
		if origin.Subagent.ThreadSpawn.Role != "" {
			src.Metadata["agent_role"] = origin.Subagent.ThreadSpawn.Role
		}
	} else if bytes.HasPrefix(m.Source, []byte(`{"subagent":`)) {
		// Codex's own session, such as the guardian that reviews commands. Lists skip it.
		src.Metadata["relationship"] = "internal"
	}

	if m.ID != "" {
		src.Ref.SessionID = m.ID
	}
	if m.Cwd != "" {
		src.Metadata["cwd"] = m.Cwd
		src.Metadata["title"] = filepath.Base(m.Cwd)
	}
	if m.CliVersion != "" {
		src.Metadata["cli_version"] = m.CliVersion
	}
	if m.ModelProvider != "" {
		src.Metadata["model_provider"] = m.ModelProvider
	}
}

func payloadType(raw json.RawMessage) string {
	var p struct {
		Type string `json:"type"`
	}
	json.Unmarshal(raw, &p)
	return p.Type
}

// failedCommand converts an item_completed event whose CommandExecution item
// exited non-zero. The entry is named after the item type — the function_call
// that started it carries a different id, so there is nothing to pair with —
// and retains the command argv as its structured input. Its text ends with the
// exit status, which the output alone omits.
func failedCommand(raw json.RawMessage, ts time.Time) (session.Entry, bool) {
	var p struct {
		Item struct {
			Type     string          `json:"type"`
			Command  json.RawMessage `json:"command"`
			ExitCode *int            `json:"exit_code"`
			Output   string          `json:"aggregated_output"`
		} `json:"item"`
	}
	if json.Unmarshal(raw, &p) != nil || p.Item.Type != "CommandExecution" {
		return session.Entry{}, false
	}
	if p.Item.ExitCode == nil || *p.Item.ExitCode == 0 {
		return session.Entry{}, false
	}
	text := strings.TrimRight(p.Item.Output, "\n")
	if text != "" {
		text += "\n"
	}
	text += fmt.Sprintf("exit status %d", *p.Item.ExitCode)
	return session.Failure(p.Item.Type, p.Item.Command, text, ts), true
}

// codexQuestions are the arguments of a request_user_input call.
type codexQuestions struct {
	Questions []struct {
		ID       string `json:"id"`
		Question string `json:"question"`
	} `json:"questions"`
}

// codexAnswers is what the user picked, by question id.
type codexAnswers map[string]struct {
	Answers []string `json:"answers"`
}

// text puts each question's answers under it.
func (q codexQuestions) text(picked codexAnswers) string {
	var lines []string
	for _, one := range q.Questions {
		lines = append(append(lines, one.Question), picked[one.ID].Answers...)
	}
	return strings.Join(lines, "\n")
}

// question reads the records in which Codex asks the user something, and the
// user's reply: a request_user_input call and its output, or, when Codex does
// not wait, an item_completed message with questions. It returns at most one entry.
func question(asked map[string]codexQuestions, raw json.RawMessage, ts time.Time) []session.Entry {
	if len(asked) == 0 && !bytes.Contains(raw, []byte("questions")) {
		return nil // nearly every record; decoding them all slows a listing
	}
	var r struct {
		Name   string `json:"name"`
		CallID string `json:"call_id"`
		Args   string `json:"arguments"`
		Output string `json:"output"`
		Item   struct {
			Questions []struct{} `json:"questions"`
			Content   []struct {
				Text string `json:"text"` // spells out the questions and options
			} `json:"content"`
		} `json:"item"`
	}
	json.Unmarshal(raw, &r) // other records reuse these names with other shapes
	var text string
	if len(r.Item.Questions) > 0 && len(r.Item.Content) > 0 {
		text = r.Item.Content[0].Text
	} else if r.Name == "request_user_input" {
		var q codexQuestions
		json.Unmarshal([]byte(r.Args), &q)
		asked[r.CallID] = q
		text = q.text(nil)
	} else if q, ok := asked[r.CallID]; ok {
		var reply struct {
			Answers codexAnswers `json:"answers"`
		}
		if json.Unmarshal([]byte(r.Output), &reply); len(reply.Answers) > 0 {
			return []session.Entry{session.Answer(nil, q.text(reply.Answers), ts)}
		}
	}
	if text == "" {
		return nil
	}
	return []session.Entry{{Kind: session.KindMessage, Role: session.RoleAssistant, Text: text, Time: ts}}
}

// toolCall converts a response item the model spent on a tool. Codex spells the
// input four ways: function_call arguments as JSON encoded in a string,
// tool_search_call arguments as an object, custom_tool_call input as raw text (an
// exec script or an apply_patch patch), and a web_search_call's action. The
// last has no name, so the entry takes the item type.
func toolCall(raw json.RawMessage, ts time.Time) session.Entry {
	var c struct {
		Type      string          `json:"type"`
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
		Input     json.RawMessage `json:"input"`
		Action    json.RawMessage `json:"action"`
	}
	json.Unmarshal(raw, &c)
	input := c.Arguments
	var encoded string
	if json.Unmarshal(c.Arguments, &encoded) == nil {
		input = json.RawMessage(encoded)
	}
	if c.Input != nil {
		input = c.Input
	} else if c.Action != nil {
		input = c.Action
	}
	if c.Name == "" {
		c.Name = c.Type
	}
	return session.ToolCall(c.Name, input, ts)
}

// exitStatus prefixes the suffix failedCommand appends to a failed command. It
// is the only visible text this package writes rather than decodes, so it is the
// only text a listing query can match that the session file does not contain.
const exitStatus = "exit status "

// mayDeriveMatch reports whether q could be found inside a synthesized
// "exit status N" suffix, which the raw-bytes prefilter cannot see. failedCommand
// joins that suffix to the decoded output with a newline and the prefilter never
// decides a query containing a control byte, so a query that reaches here matches
// either wholly inside the decoded output, which the file does contain, or wholly
// inside this suffix. Trailing digits stand in for the unknown status, which at
// worst makes an all-digit query undecidable.
func mayDeriveMatch(q string) bool {
	q = strings.TrimRight(strings.ToLower(q), "0123456789")
	return strings.Contains(exitStatus, q)
}

func decodeEvent(raw json.RawMessage) string {
	var e codexEvent
	json.Unmarshal(raw, &e)
	if e.Message != "" {
		return e.Message
	}
	return e.Text
}

func normalizeRole(role string) string {
	switch role {
	case session.RoleUser, session.RoleAssistant:
		return role
	default:
		return ""
	}
}

func joinContent(m codexMessage) string {
	var parts []string
	for _, c := range m.Content {
		if c.Text == "" {
			continue
		}
		switch c.Type {
		case "input_text", "output_text", "text":
			parts = append(parts, c.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// injectionTags wrap the environment, project context, app state, and interrupt
// notices Codex feeds in as user turns.
var injectionTags = []string{"INSTRUCTIONS", "skill", "user_instructions", "environment_context", "system-reminder",
	"recommended_plugins", "turn_aborted", "codex_internal_context", "hook_prompt",
	"external_codex_apps_open_page", "external_codex_apps_writing_block_edits"}

// isInjectedUserText reports whether a user message is environment/context that
// Codex injects as a user turn rather than something the person typed: the
// project-doc preamble (e.g. "# AGENTS.md instructions for …"), or blocks
// wrapped in a known injection tag.
//
// One turn can carry several of these at once — a plugin catalog, then the
// project-doc preamble — so the test is that *nothing but* envelopes is there:
// strip them one by one and report true only when nothing a person wrote is
// left.
func isInjectedUserText(s string) bool {
	t := strings.TrimSpace(s)
	if t == "" {
		return false
	}
	for {
		rest, ok := trimEnvelope(t)
		if !ok {
			return false
		}
		if t = strings.TrimSpace(rest); t == "" {
			return true
		}
	}
}

// trimEnvelope removes one leading injection envelope — a known tag block, or
// the heading line that introduces a project-doc <INSTRUCTIONS> block — and
// reports whether it found one.
func trimEnvelope(t string) (string, bool) {
	for _, tag := range injectionTags {
		open, closing := "<"+tag+">", "</"+tag+">"
		if tag == "codex_internal_context" || tag == "hook_prompt" {
			open = "<" + tag + " " // these two carry attributes
		}
		if !strings.HasPrefix(t, open) {
			continue
		}
		if i := strings.Index(t, closing); i >= 0 {
			return t[i+len(closing):], true
		}
	}
	// The preamble is a heading naming the doc ("# AGENTS.md instructions
	// for …", or just "# AGENTS.md instructions") ahead of its block; the
	// block itself is what makes the match safe.
	if strings.HasPrefix(t, "# ") && strings.Contains(firstLine(t), "instructions") {
		if rest := strings.TrimSpace(strings.TrimPrefix(t, firstLine(t))); strings.HasPrefix(rest, "<INSTRUCTIONS>") {
			return rest, true
		}
	}
	return "", false
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}
