// Package claude implements session.Provider over Claude Code history: project
// JSONL under $CLAUDE_CONFIG_DIR/projects/**/<uuid>.jsonl (default
// ~/.claude).
//
// Claude Code does not publish a schema for these transcripts; the record types
// below were derived from real files, which is why the parser ignores anything
// it does not recognize rather than assuming a fixed shape.
//
// Useful records: top-level user and assistant entries; message.content as a
// string or as text blocks; compact summaries from the known compact/summary
// system records; custom-title, ai-title, cwd, gitBranch, sessionId, and
// timestamp for metadata and listing. A custom-title is the name the Claude app
// or /rename gave the session; it outranks ai-title, and the last one wins.
//
// A tool_result block with is_error set becomes a failure entry, paired
// through tool_use_id with the assistant's tool_use block for the tool's name
// and input. Successful results are not on the timeline, except the reply to
// AskUserQuestion, which is a user turn. Each tool_use and
// server_tool_use block becomes a tool-call entry after its record's text.
//
// A message the user typed while the agent was working is folded into the
// running turn: it is recorded as a queued_command attachment and, unlike one
// sent between turns, as no user record (seen in 2.1.219 to 2.1.358).
//
// A system/away_summary record becomes a recap entry: the note Claude Code
// writes while the user is away (seen in 2.1.329 to 2.1.358).
//
// Ignored by default: successful tool_result, thinking, queue/mode/
// permission bookkeeping, file-history snapshots, last-prompt, subagent
// (isSidechain) and injected (isMeta) entries, user records the harness wrote
// itself (see harnessWrappers), subagent files under */subagents/*, and
// .claude/transcripts/ses_*.jsonl (v1).
package claude

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
)

// Provider reads Claude Code project transcripts.
type Provider struct{}

// New returns a Claude provider.
func New() *Provider { return &Provider{} }

var _ session.Provider = (*Provider)(nil)

func (p *Provider) Resolve(ctx context.Context, roots session.Roots, id string) (session.Source, error) {
	files, err := sessionFiles(roots.Claude)
	if err != nil {
		return session.Source{}, err
	}
	if len(files) == 0 {
		return session.Source{}, fmt.Errorf("claude: no sessions found under %s", roots.Claude)
	}
	if id == "" {
		return readMeta(files[0])
	}
	for _, fi := range files {
		// The session id is the file's base name; confirm against the records.
		if strings.TrimSuffix(filepath.Base(fi.path), ".jsonl") != id {
			continue
		}
		return readMeta(fi)
	}
	for _, fi := range files {
		src, err := readMeta(fi)
		if err == nil && src.Ref.SessionID == id {
			return src, nil
		}
	}
	return session.Source{}, fmt.Errorf("claude: no session with id %q", id)
}

func (p *Provider) Read(ctx context.Context, src session.Source) (session.Thread, error) {
	if src.Path == "" {
		return session.Thread{}, errors.New("claude: source has no path")
	}
	info, err := os.Stat(src.Path)
	if err != nil {
		return session.Thread{}, err
	}
	return readThread(fileInfo{path: src.Path, mod: info.ModTime()})
}

func (p *Provider) List(ctx context.Context, roots session.Roots, opts session.ListOptions) ([]session.Summary, error) {
	return listSessions(roots.Claude, opts)
}

// --- file enumeration -------------------------------------------------------

type fileInfo struct {
	path string
	mod  time.Time
}

// sessionFiles returns every project transcript under <root>/projects, newest
// first. Subagent sidechain files are skipped.
func sessionFiles(root string) ([]fileInfo, error) {
	dir := filepath.Join(root, "projects")
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var files []fileInfo
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".jsonl") {
			return nil
		}
		if strings.Contains(p, string(filepath.Separator)+"subagents"+string(filepath.Separator)) {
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

// --- listing ----------------------------------------------------------------

// listSessions walks files newest-first and collects up to limit summaries.
// When cwd is set, only sessions whose working directory matches exactly are
// included.
func listSessions(root string, opts session.ListOptions) ([]session.Summary, error) {
	files, err := sessionFiles(root)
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
		if err != nil || !opts.Listable(&t) {
			continue
		}
		if !opts.Matches(t) {
			continue
		}
		out = append(out, opts.Summarize(t))
	}
	for i := range out {
		out[i].Rank = i + 1
	}
	return out, nil
}

// --- parsing ----------------------------------------------------------------

type claudeLine struct {
	Type              string          `json:"type"`
	Subtype           string          `json:"subtype"` // system
	Content           json.RawMessage `json:"content"` // system: usually a string
	SessionID         string          `json:"sessionId"`
	Cwd               string          `json:"cwd"`
	GitBranch         string          `json:"gitBranch"`
	Timestamp         string          `json:"timestamp"`
	IsMeta            bool            `json:"isMeta"`
	IsSidechain       bool            `json:"isSidechain"`
	IsCompactSummary  bool            `json:"isCompactSummary"`
	IsApiErrorMessage bool            `json:"isApiErrorMessage"`
	Error             json.RawMessage `json:"error"` // a string here, an object on system/api_error records
	AiTitle           string          `json:"aiTitle"`
	CustomTitle       string          `json:"customTitle"`
	Message           *claudeMessage  `json:"message"`
	Attachment        json.RawMessage `json:"attachment"` // its shape varies by type
}

type claudeMessage struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

// claudeBlock is one item of an array-form message.content. Only the fields a
// text, tool_use, or tool_result block needs are decoded.
type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`          // tool_use
	Name      string          `json:"name"`        // tool_use
	Input     json.RawMessage `json:"input"`       // tool_use
	ToolUseID string          `json:"tool_use_id"` // tool_result
	IsError   bool            `json:"is_error"`    // tool_result
	Content   json.RawMessage `json:"content"`     // tool_result: a string or text blocks
}

// toolCall is what a failure needs from the tool_use it answers.
type toolCall struct {
	name  string
	input json.RawMessage
}

// readMeta scans a transcript for metadata only (session id, cwd, branch,
// ai-title) without building the timeline. It reads the whole file, but Resolve
// only ever does this for a single session, so the cost is bounded.
func readMeta(fi fileInfo) (session.Source, error) {
	f, err := os.Open(fi.path)
	if err != nil {
		return session.Source{}, err
	}
	defer f.Close()

	src := newSource(fi)
	dec := json.NewDecoder(f)
	for dec.More() {
		var line claudeLine
		if dec.Decode(&line) != nil {
			break
		}
		applyMeta(&src, line)
	}
	finalizeMeta(&src)
	return src, nil
}

func readThread(fi fileInfo) (session.Thread, error) {
	f, err := os.Open(fi.path)
	if err != nil {
		return session.Thread{}, err
	}
	defer f.Close()

	src := newSource(fi)
	var entries []session.Entry
	var warnings []string
	var unknown session.UnknownTypes
	calls := map[string]toolCall{} // tool_use id → call, until its result arrives
	caveat := false                // the record before was a local command's caveat

	dec := json.NewDecoder(f)
	for dec.More() {
		var line claudeLine
		if err := dec.Decode(&line); err != nil {
			warnings = append(warnings, session.ReadStopWarning(err))
			break
		}
		applyMeta(&src, line)

		switch line.Type {
		case "user", "assistant":
			// The conversation; read below.
		case "system":
			if text := recap(line); text != "" {
				entries = append(entries, session.Entry{Kind: session.KindRecap, Text: text, Time: session.ParseTime(line.Timestamp)})
			}
			continue
		case "mode", "permission-mode", "queue-operation", "last-prompt",
			"cost-state", "started", "result", "summary", "ai-title", "custom-title", "agent-name":
			continue // session bookkeeping, UI state, and names
		case "attachment":
			// Context handed to the model, unless the user typed it mid-turn.
			if text := queuedMessage(line); text != "" {
				entries = append(entries, session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: text, Time: session.ParseTime(line.Timestamp), MidTurn: true})
			}
			continue
		case "file-history-snapshot", "file-history-delta":
			continue // the edits the agent made
		case "bridge-session", "derived-from", "fork-context-ref", "pr-link", "frame-link":
			continue // pointers to other sessions and surfaces
		case "atis-latch", "artifact-comment-monitor", "artifact-autoreact-ledger":
			continue // ledgers for host features that outlive one turn
		case "api-request", "api-request-blob", "api-request-route", "api-request-shape", "call-started",
			"tools-used", "data-flow-records", "data-flow-incomplete", "session-owner":
			continue // logs of API requests and tool use, and the account
		default:
			unknown.Add(line.Type)
			continue
		}
		if line.IsSidechain || line.Message == nil {
			continue // subagent turns live in their own thread
		}
		ts := session.ParseTime(line.Timestamp)
		blocks := decodeBlocks(line.Message.Content)
		called := -1 // where this record's first call landed; its message goes ahead of it
		for _, b := range blocks {
			switch b.Type {
			case "tool_use", "server_tool_use":
				if b.ID != "" {
					calls[b.ID] = toolCall{name: b.Name, input: b.Input}
				}
				if called < 0 {
					called = len(entries)
				}
				entries = append(entries, session.ToolCall(b.Name, b.Input, ts))
			case "tool_result":
				call := calls[b.ToolUseID]
				delete(calls, b.ToolUseID)
				if b.IsError {
					entries = append(entries, session.Failure(call.name, call.input, extractText(b.Content), ts))
				} else if call.name == "AskUserQuestion" {
					entries = append(entries, session.Answer(call.input, extractText(b.Content), ts))
				}
			}
		}
		text := joinText(blocks, line.Message.Content)
		// Claude Code files a local command — /model, /clear — as a caveat record
		// and then the command. The command changed the session rather than asked
		// the agent anything, so it is not a turn either.
		tag, _ := openTag(strings.TrimSpace(text))
		local := caveat && tag == "command-name"
		caveat = tag == "local-command-caveat"
		if line.IsApiErrorMessage {
			var reason string
			if json.Unmarshal(line.Error, &reason) != nil || reason == "" {
				reason = "api_error"
			}
			entries = append(entries, session.Entry{Kind: session.KindStop, Reason: reason, Text: text, Time: ts})
			continue
		}
		if text == "" {
			continue
		}

		if line.IsCompactSummary {
			entries = append(entries, session.Entry{Kind: session.KindCompact, Text: text, Time: ts})
			continue
		}
		if line.IsMeta {
			continue // injected environment/context, not a real turn
		}
		role := normalizeRole(line.Message.Role)
		if role == "" {
			continue
		}
		if role == session.RoleUser {
			if text = userText(text); local || text == "" {
				continue // a user record the harness wrote itself, or a local command
			}
		}
		if called < 0 {
			called = len(entries)
		}
		entries = slices.Insert(entries, called, session.Entry{Kind: session.KindMessage, Role: role, Text: text, Time: ts})
	}

	finalizeMeta(&src)
	return session.Thread{Source: src, Entries: entries, Warnings: unknown.AppendTo(warnings)}, nil
}

// queuedMessage is the text of an attachment holding a message the user sent
// while the agent was working, or "". Background tasks and other agents queue
// theirs in the same shape and are told apart by origin.
func queuedMessage(line claudeLine) string {
	var a struct {
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
		Origin struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	}
	if json.Unmarshal(line.Attachment, &a) != nil || line.IsSidechain ||
		a.Type != "queued_command" || a.Origin.Kind != "human" {
		return ""
	}
	return extractText(a.Prompt)
}

// recap is the text of an away_summary record without the settings hint Claude
// Code puts after it, or "" for any other record.
func recap(line claudeLine) string {
	if line.Subtype != "away_summary" || line.IsSidechain {
		return ""
	}
	text := strings.TrimSpace(extractText(line.Content))
	if i := strings.LastIndex(text, "("); i >= 0 && strings.HasSuffix(text, " recaps in /config)") {
		text = strings.TrimSpace(text[:i])
	}
	return text
}

func newSource(fi fileInfo) session.Source {
	return session.Source{
		Ref:       session.Ref{Provider: session.ProviderClaude, SessionID: strings.TrimSuffix(filepath.Base(fi.path), ".jsonl")},
		Path:      fi.path,
		UpdatedAt: fi.mod,
		Metadata:  map[string]string{},
	}
}

func applyMeta(src *session.Source, line claudeLine) {
	if line.SessionID != "" {
		src.Ref.SessionID = line.SessionID
	}
	// First writer wins, alone among these fields: a session belongs to the
	// directory it was started in, and Claude Code stamps every record with
	// wherever the agent stands at the time, so a cd into a subdirectory or a
	// worktree would otherwise move the whole session out of the listing run
	// where the user began it. A sidechain record is a subagent's, not the
	// session's, so it never claims the directory.
	if line.Cwd != "" && !line.IsSidechain && src.Metadata["cwd"] == "" {
		src.Metadata["cwd"] = line.Cwd
	}
	if line.GitBranch != "" {
		src.Metadata["branch"] = line.GitBranch
	}
	if line.CustomTitle != "" {
		src.Metadata["title"], src.Metadata["native_title"] = line.CustomTitle, line.CustomTitle
	}
	if line.AiTitle != "" && src.Metadata["native_title"] == "" {
		src.Metadata["title"] = line.AiTitle
	}
}

func finalizeMeta(src *session.Source) {
	if title := src.Metadata["title"]; title != "" {
		src.Metadata["native_title"] = title // searchable; the fallback below is not a name
	} else if cwd := src.Metadata["cwd"]; cwd != "" {
		src.Metadata["title"] = filepath.Base(cwd)
	}
}

// decodeBlocks returns the blocks of an array-form content; nil when content
// is a plain string or absent.
func decodeBlocks(raw json.RawMessage) []claudeBlock {
	var blocks []claudeBlock
	if len(raw) == 0 || raw[0] != '[' || json.Unmarshal(raw, &blocks) != nil {
		return nil
	}
	return blocks
}

// extractText is the visible text of a content field: the string itself, or
// the text blocks of an array joined by newlines.
func extractText(raw json.RawMessage) string {
	return joinText(decodeBlocks(raw), raw)
}

// joinText is extractText for content whose blocks are already decoded.
func joinText(blocks []claudeBlock, raw json.RawMessage) string {
	if blocks == nil {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return s
		}
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if b.Type == "text" && b.Text != "" {
			parts = append(parts, b.Text)
		}
	}
	return strings.Join(parts, "\n")
}

// harnessWrappers are the XML wrappers Claude Code writes into type:"user"
// records that are neither the user's words nor the user's act: a background
// task's report, what a local command printed, its caveat, and an injected
// reminder. A ! bash line and a slash command that sends a prompt stay on the
// timeline, however noisy, because their text is the request. A local command
// is dropped in readThread by the caveat filed just before it.
//
// Only these names, and only spelled in full: markup a user pasted (<div>,
// <my-element>) is a turn they meant to send, and <system-reminder-notes> is
// not <system-reminder>.
var harnessWrappers = map[string]bool{
	"local-command-caveat": true, "local-command-stdout": true,
	"system-reminder": true, "task-notification": true,
}

// userText is what a user record says once the harness's part is read off:
// nothing when the record is only harness wrappers, of which it can carry
// several in a row. A wrapper with no closing tag is not one the harness wrote.
//
// Before real text only a reminder is cut, because Claude Desktop saves its own
// ahead of the typed prompt. Cutting the rest would risk the words of a user
// whose message happens to open with <command-name>.
func userText(text string) string {
	rest := strings.TrimSpace(text)
	for {
		name, ok := openTag(rest)
		if !ok || !harnessWrappers[name] {
			return text
		}
		_, end := session.IndexFold(rest, "</"+name+">")
		if end < 0 {
			return text
		}
		if rest = strings.TrimSpace(rest[end:]); rest == "" || name == "system-reminder" {
			text = rest
		}
	}
}

// openTag returns the lowercased name of a bare <name> element opening s.
// Anything else — attributes, a closing tag, a name with punctuation — is not
// one of the wrappers, which the harness always writes bare.
func openTag(s string) (string, bool) {
	if !strings.HasPrefix(s, "<") {
		return "", false
	}
	end := strings.IndexByte(s, '>')
	if end < 2 {
		return "", false
	}
	name := s[1:end]
	for _, r := range name {
		if r != '-' && r != '_' && !('0' <= r && r <= '9') && !('a' <= r && r <= 'z') && !('A' <= r && r <= 'Z') {
			return "", false
		}
	}
	return strings.ToLower(name), true
}

func normalizeRole(role string) string {
	switch role {
	case session.RoleUser, session.RoleAssistant:
		return role
	default:
		return ""
	}
}
