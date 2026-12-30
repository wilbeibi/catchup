// Package piagent implements session.Provider over Pi coding agent history:
// JSONL files under $PI_CODING_AGENT_DIR/sessions (default ~/.pi/agent).
//
// Format reference, source of truth for the record shapes and the parentId tree:
// https://github.com/earendil-works/pi/blob/main/packages/coding-agent/docs/session-format.md
//
// Useful records: session.{id,cwd,timestamp,parentSession} for metadata;
// model_change.{provider,modelId} and assistant message provider/model on the
// current parent chain for model metadata; session_info.name for title;
// message.role user/assistant with text content for the timeline;
// compaction.summary as a compaction marker, placed at the entry named by
// compaction.firstKeptEntryId — the tail pi went on holding sits below it, so
// the marker is where the agent's own resumed context begins;
// branch_summary.summary as an abandoned-branch recap.
//
// A toolResult message with isError set becomes a failure entry, paired
// through toolCallId with the assistant's toolCall block for the arguments;
// the result names its own tool. Successful results are not on the timeline,
// except the reply to the ask_user_question extension tool, which is a user turn.
//
// toolCall blocks become tool-call entries, except in a reply that ended in
// "error" or "aborted" (the user's Esc): pi never ran those. An "error" is also
// a stop entry, even where pi went on to retry by itself.
//
// A user message was typed mid-turn if it comes between a tool result and the
// next reply, or after the context_edit that hides a failed reply, which pi
// writes before it waits to retry. One sent after a run that ended at such a
// point (pi was killed, the wait was cancelled) looks the same.
//
// Ignored by default: successful toolResult messages, thinking blocks, labels,
// custom entries and messages, and token usage.
//
// Checked against pi 1.12.0 and pi-subagents 0.91.0.
package piagent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

// Provider reads Pi coding agent session files.
type Provider struct{}

// New returns a Pi provider.
func New() *Provider { return &Provider{} }

var _ session.Provider = (*Provider)(nil)

func (p *Provider) Resolve(ctx context.Context, roots session.Roots, id string) (session.Source, error) {
	if id == "" {
		return session.Source{}, fmt.Errorf("pi-agent: missing session id")
	}
	files, err := sessionFiles(roots.PiAgent, true)
	if err != nil {
		return session.Source{}, err
	}
	if len(files) == 0 {
		return session.Source{}, fmt.Errorf("pi-agent: no sessions found under %s", roots.PiAgent)
	}
	if src, ok := findByID(files, id, true); ok {
		return src, nil
	}
	if src, ok := findByID(files, id, false); ok {
		return src, nil
	}
	return session.Source{}, fmt.Errorf("pi-agent: no session with id %q", id)
}

func (p *Provider) Read(ctx context.Context, src session.Source) (session.Thread, error) {
	if src.Path == "" {
		return session.Thread{}, errors.New("pi-agent: source has no path")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return session.Thread{}, err
	}
	return readThread(fileInfo{path: src.Path, mod: info.ModTime()})
}

func (p *Provider) List(ctx context.Context, roots session.Roots, opts session.ListOptions) ([]session.Summary, error) {
	return listSessions(roots.PiAgent, opts)
}

// --- file enumeration -------------------------------------------------------

type fileInfo struct {
	path string
	mod  time.Time
}

// sessionFiles returns the Pi JSONL sessions under <root>/sessions, newest
// first. Pi stores sessions one directory per cwd and lists nothing below that,
// where pi-subagents keeps its runs; nested adds those.
func sessionFiles(root string, nested bool) ([]fileInfo, error) {
	dir := filepath.Join(root, "sessions")
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var files []fileInfo
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if rel, _ := filepath.Rel(dir, p); !nested && strings.Count(rel, string(filepath.Separator)) > 1 {
			return nil
		}
		if info, e := d.Info(); e == nil {
			files = append(files, fileInfo{path: p, mod: info.ModTime()})
		}
		return nil
	})
	sort.Slice(files, func(i, j int) bool { return files[i].mod.After(files[j].mod) })
	return files, err
}

func findByID(files []fileInfo, id string, requireNameHit bool) (session.Source, bool) {
	for _, fi := range files {
		if requireNameHit && !strings.Contains(filepath.Base(fi.path), id) {
			continue
		}
		src, err := readMeta(fi)
		if err == nil && src.Ref.SessionID == id {
			return src, true
		}
	}
	return session.Source{}, false
}

// --- listing ----------------------------------------------------------------

func listSessions(root string, opts session.ListOptions) ([]session.Summary, error) {
	files, err := sessionFiles(root, false)
	if err != nil {
		return nil, err
	}
	limit := opts.EffectiveLimit()
	out := make([]session.Summary, 0, limit)
	for _, fi := range files {
		if len(out) >= limit {
			break
		}
		if opts.Query != "" || opts.Cwd != "" {
			raw, err := os.ReadFile(fi.path)
			if err != nil || !opts.MayMatch(raw) {
				continue
			}
		}
		t, err := readThread(fi)
		if err != nil {
			continue
		}
		if row, ok := opts.Summarize(t); ok {
			out = append(out, row)
		}
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

// --- parsing ----------------------------------------------------------------

type piLine struct {
	Type      string    `json:"type"`
	ID        string    `json:"id"`
	ParentID  string    `json:"parentId"`
	Timestamp string    `json:"timestamp"`
	Cwd       string    `json:"cwd"`
	Parent    string    `json:"parentSession"`
	Name      string    `json:"name"`
	Provider  string    `json:"provider"`
	ModelID   string    `json:"modelId"`
	Summary   string    `json:"summary"`
	Message   piMessage `json:"message"`

	// FirstKeptEntryID is set on a compaction record: the first entry pi went
	// on holding verbatim once the summary had replaced everything above it.
	FirstKeptEntryID string `json:"firstKeptEntryId"`
}

type piMessage struct {
	Role       string          `json:"role"`
	Timestamp  int64           `json:"timestamp"`
	Provider   string          `json:"provider"`
	Model      string          `json:"model"`
	ToolCallID string          `json:"toolCallId"`   // toolResult
	ToolName   string          `json:"toolName"`     // toolResult
	IsError    bool            `json:"isError"`      // toolResult
	StopReason string          `json:"stopReason"`   // assistant
	Error      string          `json:"errorMessage"` // assistant, with stopReason "error"
	Content    json.RawMessage `json:"content"`
}

type piBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`        // toolCall
	Name      string          `json:"name"`      // toolCall
	Arguments json.RawMessage `json:"arguments"` // toolCall
}

// readMeta delegates instead of doing a cheap metadata-only scan like the
// codex/claude providers: pi's session id and current model both sit behind
// currentPath, so a "lighter" read would parse the whole file anyway.
func readMeta(fi fileInfo) (session.Source, error) {
	t, err := readThread(fi)
	return t.Source, err
}

func readThread(fi fileInfo) (session.Thread, error) {
	f, err := os.Open(fi.path)
	if err != nil {
		return session.Thread{}, err
	}
	defer f.Close()

	src := newSource(fi)
	var warnings []string
	var unknown session.UnknownTypes
	var lines []piLine

	dec := json.NewDecoder(f)
	for dec.More() {
		var line piLine
		if err := dec.Decode(&line); err != nil {
			warnings = append(warnings, session.ReadStopWarning(err))
			break
		}
		switch line.Type {
		case "session", "session_info", "message", "compaction", "branch_summary", "context_edit":
			// The header, the timeline, and the seams: read below.
		case "model_change", "thinking_level_change", "custom", "custom_message", "label", "usage":
			// Session bookkeeping — settings changes, extension state, labels, spending.
		default:
			unknown.Add(line.Type)
		}
		lines = append(lines, line)
	}

	path := currentPath(lines)
	applyFileMeta(&src, lines)
	applyPathModelMeta(&src, path)
	finalizeMeta(&src)
	return session.Thread{Source: src, Entries: pathEntries(path), Warnings: unknown.AppendTo(warnings)}, nil
}

func newSource(fi fileInfo) session.Source {
	return session.Source{
		Ref:       session.Ref{Provider: session.ProviderPiAgent},
		Path:      fi.path,
		UpdatedAt: fi.mod,
		Metadata:  map[string]string{},
	}
}

// applyFileMeta scans every line, not just the active branch, because the
// session header and session_info sit off the parentId path. A title set on an
// abandoned branch can win as a result, which is fine — titles aren't per-branch.
func applyFileMeta(src *session.Source, lines []piLine) {
	for _, line := range lines {
		switch line.Type {
		case "session":
			if line.ID != "" {
				src.Ref.SessionID = line.ID
			}
			if line.Cwd != "" {
				src.Metadata["cwd"] = line.Cwd
			}
			if line.Parent != "" {
				src.Metadata["parent"] = line.Parent
				src.Metadata["relationship"] = "fork"
			}
		case "session_info":
			src.Metadata["title"] = strings.TrimSpace(line.Name)
		}
	}
}

// applyPathModelMeta keeps the last writer on the branch, so a bare
// message.model ("claude-sonnet-4") deliberately overrides an earlier
// model_change.modelId ("anthropic/claude-sonnet-4"): the assistant message
// records what actually answered.
func applyPathModelMeta(src *session.Source, path []piLine) {
	for _, line := range path {
		switch line.Type {
		case "model_change":
			if line.ModelID != "" {
				src.Metadata["model"] = line.ModelID
			}
			if line.Provider != "" {
				src.Metadata["model_provider"] = line.Provider
			}
		case "message":
			if line.Message.Role == session.RoleAssistant {
				if line.Message.Model != "" {
					src.Metadata["model"] = line.Message.Model
				}
				if line.Message.Provider != "" {
					src.Metadata["model_provider"] = line.Message.Provider
				}
			}
		}
	}
}

// currentPath walks the active branch leaf→root. There is deliberately no
// fallback for an entry missing parentId: pi sets it on every non-root entry,
// and migrates older linkless sessions before we ever read one, so a broken
// chain means a corrupt file rather than a shape worth limping along with. seen
// guards against a cycle in such a file.
func currentPath(lines []piLine) []piLine {
	byID := make(map[string]piLine, len(lines))
	var leaf string
	for _, line := range lines {
		if line.Type == "session" || line.ID == "" {
			continue
		}
		byID[line.ID] = line
		leaf = line.ID
	}
	if leaf == "" {
		return nil
	}
	var path []piLine
	seen := map[string]bool{}
	for id := leaf; id != ""; {
		line, ok := byID[id]
		if !ok || seen[id] {
			break
		}
		path = append(path, line)
		seen[id] = true
		id = line.ParentID
	}
	for i, j := 0, len(path)-1; i < j; i, j = i+1, j-1 {
		path[i], path[j] = path[j], path[i]
	}
	return path
}

func pathEntries(path []piLine) []session.Entry {
	var entries []session.Entry
	var marks []piCompaction
	at := map[string]int{}        // record id → where that record's entries begin
	calls := map[string]piBlock{} // toolCall id → block, until its result arrives
	atWork := false               // the agent has yet to reply to a tool result or to retry
	stop := ""                    // how the last reply ended
	for _, line := range path {
		if line.ID != "" {
			at[line.ID] = len(entries)
		}
		switch line.Type {
		case "message":
			if line.Message.Role == "toolResult" {
				atWork = true
				call := calls[line.Message.ToolCallID]
				delete(calls, line.Message.ToolCallID)
				if line.Message.IsError {
					entries = append(entries, failureEntry(line, call))
				} else if line.Message.ToolName == "ask_user_question" {
					entries = append(entries, session.Answer(call.Arguments, extractText(line.Message.Content), messageTime(line)))
				}
				continue
			}
			atWork = atWork && line.Message.Role != session.RoleAssistant
			if e, ok := messageEntry(line); ok {
				e.MidTurn = atWork
				entries = append(entries, e)
			}
			stop = line.Message.StopReason
			for _, b := range decodeBlocks(line.Message.Content) {
				if b.Type == "toolCall" && b.ID != "" {
					calls[b.ID] = b
					if stop != "error" && stop != "aborted" {
						entries = append(entries, session.ToolCall(b.Name, b.Arguments, messageTime(line)))
					}
				}
			}
			if stop == "error" {
				entries = append(entries, session.Entry{Kind: session.KindStop, Reason: stop, Text: line.Message.Error, Time: messageTime(line)})
			}
		case "context_edit":
			atWork = atWork || stop == "error"
		case "compaction":
			marks = append(marks, piCompaction{line: line, pos: len(entries)})
		case "branch_summary":
			// The branch left behind via /tree. Not KindCompact — see the kind
			// docs in session.go.
			if line.Summary != "" {
				entries = append(entries, branchEntry(line))
			}
		}
	}
	return withCompactions(entries, marks, at)
}

// piCompaction is a compaction record held back until its seam is known: line
// names the entry it kept first, pos is where the record itself sits.
type piCompaction struct {
	line piLine
	pos  int
}

// withCompactions places each compaction marker at the seam its record names
// rather than where the record happens to sit in the file. Pi replaces the
// context above the seam with the summary and keeps everything from the seam
// down, so the marker belongs there: that is where "the turns the agent still
// had" begins, which is what --since-compact is asking. A seam that names no
// entry on this branch falls back to the record's own place.
func withCompactions(entries []session.Entry, marks []piCompaction, at map[string]int) []session.Entry {
	if len(marks) == 0 {
		return entries
	}
	inserts := make(map[int][]session.Entry, len(marks))
	for _, m := range marks {
		i, ok := at[m.line.FirstKeptEntryID]
		if !ok || i > m.pos {
			i = m.pos
		}
		inserts[i] = append(inserts[i], compactEntry(m.line))
	}
	out := make([]session.Entry, 0, len(entries)+len(marks))
	for i := 0; i <= len(entries); i++ {
		out = append(out, inserts[i]...)
		if i < len(entries) {
			out = append(out, entries[i])
		}
	}
	return out
}

func messageEntry(line piLine) (session.Entry, bool) {
	if line.Type != "message" {
		return session.Entry{}, false
	}
	role := normalizeRole(line.Message.Role)
	if role == "" {
		return session.Entry{}, false
	}
	text := extractText(line.Message.Content)
	if text == "" {
		return session.Entry{}, false
	}
	return session.Entry{Kind: session.KindMessage, Role: role, Text: text, Time: messageTime(line)}, true
}

// failureEntry converts a toolResult message marked isError. The result names
// its tool; the call it answers, when found on the branch, supplies the
// arguments.
func failureEntry(line piLine, call piBlock) session.Entry {
	tool := line.Message.ToolName
	if tool == "" {
		tool = call.Name
	}
	return session.Failure(tool, call.Arguments, extractText(line.Message.Content), messageTime(line))
}

// messageTime prefers the message's own millisecond stamp over the record's.
func messageTime(line piLine) time.Time {
	if line.Message.Timestamp > 0 {
		return time.UnixMilli(line.Message.Timestamp)
	}
	return session.ParseTime(line.Timestamp)
}

func compactEntry(line piLine) session.Entry {
	return session.Entry{Kind: session.KindCompact, Text: line.Summary, Time: session.ParseTime(line.Timestamp)}
}

func branchEntry(line piLine) session.Entry {
	return session.Entry{Kind: session.KindBranch, Text: line.Summary, Time: session.ParseTime(line.Timestamp)}
}

func finalizeMeta(src *session.Source) {
	if src.Metadata["title"] == "" {
		if cwd := src.Metadata["cwd"]; cwd != "" {
			src.Metadata["title"] = filepath.Base(cwd)
		}
	}
}

func normalizeRole(role string) string {
	switch role {
	case session.RoleUser, session.RoleAssistant:
		return role
	default:
		return ""
	}
}

func extractText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []string
	for _, b := range decodeBlocks(raw) {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// decodeBlocks returns the blocks of an array-form content; nil when content
// is a plain string or absent.
func decodeBlocks(raw json.RawMessage) []piBlock {
	var blocks []piBlock
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	return blocks
}
