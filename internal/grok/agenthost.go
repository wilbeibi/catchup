// Grok 2.0.7 (11c359439e88, public 1.0.98) [unified], inspected 2026-12-01 against
// live sessions and host-dist/bin/xai-grok-agent-host.cjs: unified agent-host
// stores per-session history in <GROK_HOME>/agent-host/sessions/<id>/
// {meta.json,session.sqlite} and daemon exec records in
// <GROK_HOME>/agent-host/data.sqlite. Compaction boundaries, manifestVersion 2
// linear roots, and API stop events have not been observed in live logs and are
// unverified; per-message timestamps are absent from session.sqlite.
package grok

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
	"github.com/wilbeibi/catchup/internal/sqlitedb"
)

const (
	hostSessionDB   = "session.sqlite"
	emptyRootSHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	execConfigPfx   = "agentHostDaemon:execConfig:"
)

type hostMeta struct {
	SessionID           string   `json:"sessionId"`
	CreatedAtMs         int64    `json:"createdAtMs"`
	UpdatedAtMs         int64    `json:"updatedAtMs"`
	Title               string   `json:"title"`
	IsArchived          bool     `json:"isArchived"`
	WorkspacePaths      []string `json:"workspacePaths"`
	LatestRootBlobIDHex string   `json:"latestRootBlobIdHex"`
}

type hostExec struct {
	ForkedFromSessionID string `json:"forkedFromSessionId"`
	Parent              *struct {
		ParentSessionID string `json:"parentSessionId"`
	} `json:"parent"`
	SideChat *struct {
		ParentSessionID string `json:"parentSessionId"`
	} `json:"sideChat"`
}

// IsAgentHost reports whether src points at an agent-host session directory.
func IsAgentHost(src session.Source) bool {
	if src.Path == "" {
		return false
	}
	_, err := os.Stat(filepath.Join(src.Path, hostSessionDB))
	return err == nil
}

// ResolveAgentHost locates a single agent-host session by exact id.
func ResolveAgentHost(ctx context.Context, root, id string) (session.Source, bool, error) {
	if root == "" || id == "" || filepath.Base(id) != id || id == "." || id == ".." {
		return session.Source{}, false, nil
	}
	dir := filepath.Join(root, "agent-host", "sessions", id)
	if _, err := os.Stat(filepath.Join(dir, hostSessionDB)); err != nil {
		return session.Source{}, false, nil
	}
	execs, err := readExecConfigs(ctx, root)
	if err != nil {
		return session.Source{}, false, err
	}
	in, ok := loadHostSession(dir, id, execs[id])
	if !ok {
		return session.Source{}, false, nil
	}
	return in.source(), true, nil
}

func enumerateAgentHost(ctx context.Context, root string) ([]sessionInfo, error) {
	if root == "" {
		return nil, nil
	}
	base := filepath.Join(root, "agent-host", "sessions")
	ents, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	execs, err := readExecConfigs(ctx, root)
	if err != nil {
		return nil, err
	}
	var out []sessionInfo
	for _, ent := range ents {
		if ent.IsDir() {
			id := ent.Name()
			if in, ok := loadHostSession(filepath.Join(base, id), id, execs[id]); ok {
				out = append(out, in)
			}
		}
	}
	return out, nil
}

func loadHostSession(dir, fallbackID string, exec hostExec) (sessionInfo, bool) {
	if _, err := os.Stat(filepath.Join(dir, hostSessionDB)); err != nil {
		return sessionInfo{}, false
	}
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return sessionInfo{}, false
	}
	var meta hostMeta
	if json.Unmarshal(raw, &meta) != nil {
		return sessionInfo{}, false
	}
	id := meta.SessionID
	if id == "" {
		id = fallbackID
	}
	var cwd string
	for _, p := range meta.WorkspacePaths {
		if p != "" {
			cwd = p
			break
		}
	}
	title := strings.TrimSpace(meta.Title)
	if title == "New Agent" {
		title = ""
	}
	var when time.Time
	if meta.UpdatedAtMs > 0 {
		when = time.UnixMilli(meta.UpdatedAtMs)
	} else if meta.CreatedAtMs > 0 {
		when = time.UnixMilli(meta.CreatedAtMs)
	}
	s := grokSummary{GeneratedTitle: title}
	s.Info.ID, s.Info.Cwd = id, cwd
	if exec.ForkedFromSessionID != "" {
		s.SessionKind, s.ParentSessionID = "fork", exec.ForkedFromSessionID
	} else if exec.Parent != nil && exec.Parent.ParentSessionID != "" {
		s.SessionKind, s.ParentSessionID = "subagent", exec.Parent.ParentSessionID
	} else if exec.SideChat != nil && exec.SideChat.ParentSessionID != "" {
		s.SessionKind, s.ParentSessionID = "subagent", exec.SideChat.ParentSessionID
	}
	if meta.IsArchived {
		archived := true
		s.Hidden = &archived
	}
	emptyRoot := meta.LatestRootBlobIDHex == "" || meta.LatestRootBlobIDHex == emptyRootSHA256
	st, walErr := os.Stat(filepath.Join(dir, hostSessionDB+"-wal"))
	husk := meta.UpdatedAtMs <= 0 && emptyRoot && exec.ForkedFromSessionID == "" && (walErr != nil || st.Size() == 0)
	return sessionInfo{dir: dir, sum: s, when: when, host: true, husk: husk}, true
}

func readExecConfigs(ctx context.Context, root string) (map[string]hostExec, error) {
	path := filepath.Join(root, "agent-host", "data.sqlite")
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	db, err := sqlitedb.Open(path)
	if err != nil {
		return nil, fmt.Errorf("grok: %w", err)
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, `SELECT key, value FROM ItemTable WHERE key >= ? AND key < ?`, execConfigPfx, "agentHostDaemon:execConfig;")
	if err != nil {
		return nil, fmt.Errorf("grok: %w", err)
	}
	defer rows.Close()
	out := map[string]hostExec{}
	for rows.Next() {
		var key string
		var raw []byte
		if err := rows.Scan(&key, &raw); err != nil {
			return nil, fmt.Errorf("grok: %w", err)
		}
		var e hostExec
		if json.Unmarshal(raw, &e) == nil {
			out[strings.TrimPrefix(key, execConfigPfx)] = e
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("grok: %w", err)
	}
	return out, nil
}

func queryItemJSON(ctx context.Context, tx *sql.Tx, key string, dst any) (bool, error) {
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT value FROM ItemTable WHERE key=?`, key).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("grok: %s: %w", key, err)
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return false, fmt.Errorf("grok: malformed %s: %w", key, err)
	}
	return true, nil
}

// ReadAgentHost parses <src.Path>/session.sqlite into a Thread.
func ReadAgentHost(ctx context.Context, src session.Source) (session.Thread, error) {
	return readAgentHost(ctx, src, false)
}

func readAgentHost(ctx context.Context, src session.Source, stopAfterUser bool) (session.Thread, error) {
	if src.Metadata == nil {
		src.Metadata = map[string]string{}
	}
	db, err := sqlitedb.Open(filepath.Join(src.Path, hostSessionDB))
	if err != nil {
		return session.Thread{}, fmt.Errorf("grok: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return session.Thread{}, err
	}
	defer tx.Rollback()

	var manifest struct {
		ManifestVersion     int    `json:"manifestVersion"`
		LatestRootBlobIDHex string `json:"latestRootBlobIdHex"`
	}
	ok, err := queryItemJSON(ctx, tx, "agentHost:sessionManifest", &manifest)
	if err != nil {
		return session.Thread{}, err
	}
	if !ok {
		return session.Thread{Source: src}, nil
	}
	if manifest.ManifestVersion > 1 {
		return session.Thread{}, fmt.Errorf("grok: unsupported agent-host manifestVersion %d", manifest.ManifestVersion)
	}
	var proj struct {
		Title string `json:"title"`
	}
	if ok, err := queryItemJSON(ctx, tx, "agentHost:listingProjection", &proj); err != nil && ctx.Err() != nil {
		return session.Thread{}, err
	} else if ok {
		if t := strings.TrimSpace(proj.Title); t != "" && t != "New Agent" {
			src.Metadata["title"], src.Metadata["native_title"] = t, t
		}
	}
	if src.Metadata["title"] == "" && src.Metadata["cwd"] != "" {
		src.Metadata["title"] = filepath.Base(src.Metadata["cwd"])
	}
	var turnModel struct {
		ModelID string `json:"modelId"`
	}
	if ok, err := queryItemJSON(ctx, tx, "agentHost:turnModel", &turnModel); err != nil && ctx.Err() != nil {
		return session.Thread{}, err
	} else if ok && turnModel.ModelID != "" {
		src.Metadata["model"] = turnModel.ModelID
	}
	if manifest.LatestRootBlobIDHex == "" || manifest.LatestRootBlobIDHex == emptyRootSHA256 {
		return session.Thread{Source: src}, nil
	}
	var root []byte
	if err := tx.QueryRowContext(ctx, `SELECT value FROM cursorDiskKV WHERE key=?`, "agentKv:blob:"+manifest.LatestRootBlobIDHex).Scan(&root); errors.Is(err, sql.ErrNoRows) {
		return session.Thread{Source: src, Warnings: []string{"conversation root blob missing"}}, nil
	} else if err != nil {
		return session.Thread{}, fmt.Errorf("grok: %w", err)
	}
	if len(root) == 0 {
		return session.Thread{Source: src}, nil
	}

	var entries []session.Entry
	var warnings []string
	var bs BlobStream
	for _, id := range RootBlobIDs(root) {
		var data []byte
		if err := tx.QueryRowContext(ctx, `SELECT value FROM cursorDiskKV WHERE key=?`, "agentKv:blob:"+id).Scan(&data); errors.Is(err, sql.ErrNoRows) {
			warnings = append(warnings, "skipped a missing message blob")
			continue
		} else if err != nil {
			return session.Thread{}, fmt.Errorf("grok: %w", err)
		}
		gotUser, ok := bs.Append(data, &entries)
		if !ok {
			warnings = append(warnings, "skipped a malformed message blob")
			continue
		}
		if gotUser && stopAfterUser {
			break
		}
	}
	return session.Thread{Source: src, Entries: entries, Warnings: warnings}, nil
}

// RootBlobIDs extracts the ordered 32-byte conversation blob ids from field 1
// of a ConversationStateStructure protobuf root blob.
func RootBlobIDs(root []byte) []string {
	var ids []string
	for i := 0; i < len(root); {
		tag, n := binary.Uvarint(root[i:])
		if n <= 0 {
			return ids
		}
		i += n
		field, wire := int(tag>>3), int(tag&7)
		switch wire {
		case 0:
			_, n := binary.Uvarint(root[i:])
			if n <= 0 {
				return ids
			}
			i += n
		case 1:
			i += 8
		case 5:
			i += 4
		case 2:
			length64, n := binary.Uvarint(root[i:])
			if n <= 0 {
				return ids
			}
			i += n
			length := int(length64)
			if length < 0 || i+length > len(root) {
				return ids
			}
			if field == 1 && length == 32 {
				ids = append(ids, hex.EncodeToString(root[i:i+length]))
			}
			i += length
		default:
			return ids
		}
	}
	return ids
}

type hostToolResult struct {
	IsError      bool            `json:"isError"`
	Output       json.RawMessage `json:"output"`
	OutputDigest json.RawMessage `json:"outputDigest"`
}

type hostMsg struct {
	Role            string          `json:"role"`
	Content         json.RawMessage `json:"content"`
	ProviderOptions struct {
		Cursor struct {
			IsSummary      bool            `json:"isSummary"`
			ToolCallResult *hostToolResult `json:"highLevelToolCallResult"`
		} `json:"cursor"`
	} `json:"providerOptions"`
}

type hostBlock struct {
	Type       string          `json:"type"`
	Text       string          `json:"text"`
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     json.RawMessage `json:"result"`
}

// BlobStream decodes ordered Cursor/agent-host message blobs, pairing tool-call
// inputs with subsequent failed tool-result blobs.
type BlobStream struct {
	calls    map[string]toolCall
	answered map[string]bool
}

// Append decodes one blob into entries. Non-JSON bookkeeping blobs return ok=true
// without emitting entries; malformed JSON blobs return ok=false.
func (bs *BlobStream) Append(data []byte, entries *[]session.Entry) (gotUser, ok bool) {
	if len(data) == 0 || data[0] != '{' {
		return false, true
	}
	var msg hostMsg
	if json.Unmarshal(data, &msg) != nil {
		return false, false
	}
	if bs.calls == nil {
		bs.calls = map[string]toolCall{}
		bs.answered = map[string]bool{}
	}
	return appendHostEntries(entries, msg, bs.calls, bs.answered), true
}

func appendHostEntries(entries *[]session.Entry, msg hostMsg, calls map[string]toolCall, answered map[string]bool) bool {
	switch msg.Role {
	case session.RoleUser:
		if msg.ProviderOptions.Cursor.IsSummary {
			return false
		}
		q := hostUserQuery(hostMessageText(msg.Content))
		if q == "" {
			return false
		}
		*entries = append(*entries, session.Entry{Kind: session.KindMessage, Role: session.RoleUser, Text: q})
		return true
	case session.RoleAssistant:
		var s string
		if json.Unmarshal(msg.Content, &s) == nil {
			if s != "" {
				*entries = append(*entries, session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: s})
			}
			return false
		}
		var blocks []hostBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return false
		}
		var parts []string
		flush := func() {
			if len(parts) > 0 {
				*entries = append(*entries, session.Entry{Kind: session.KindMessage, Role: session.RoleAssistant, Text: strings.Join(parts, "\n")})
				parts = parts[:0]
			}
		}
		for _, b := range blocks {
			switch b.Type {
			case "text":
				if b.Text != "" {
					parts = append(parts, b.Text)
				}
			case "tool-call":
				if b.ToolName != "" {
					flush()
					if b.ToolCallID != "" {
						calls[b.ToolCallID] = toolCall{name: b.ToolName, input: b.Args}
					}
					*entries = append(*entries, session.ToolCall(b.ToolName, b.Args, time.Time{}))
				}
			}
		}
		flush()
	case session.RoleTool:
		r := msg.ProviderOptions.Cursor.ToolCallResult
		if r == nil || (!r.IsError && !shellFailed(r.Output) && !shellFailed(r.OutputDigest)) {
			return false
		}
		var blocks []hostBlock
		if json.Unmarshal(msg.Content, &blocks) != nil {
			return false
		}
		for _, b := range blocks {
			if b.Type != "tool-result" || (b.ToolCallID != "" && answered[b.ToolCallID]) {
				continue
			}
			if b.ToolCallID != "" {
				answered[b.ToolCallID] = true
			}
			c := calls[b.ToolCallID]
			name := c.name
			if name == "" {
				name = b.ToolName
			}
			*entries = append(*entries, session.Failure(name, c.input, decodeHostToolResult(b.Result), time.Time{}))
		}
	}
	return false
}

func shellFailed(raw json.RawMessage) bool {
	if len(raw) == 0 || raw[0] != '{' {
		return false
	}
	var out struct {
		Rejected bool `json:"rejected"`
		Failure  *struct {
			ExitCode *int `json:"exitCode"`
		} `json:"failure"`
	}
	return json.Unmarshal(raw, &out) == nil && (out.Rejected || (out.Failure != nil && out.Failure.ExitCode != nil && *out.Failure.ExitCode != 0))
}

func decodeHostToolResult(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil && s != "" {
		return s
	}
	if s := textArray(raw); s != "" {
		return s
	}
	if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && string(trimmed) != "null" {
		return string(trimmed)
	}
	return "tool call failed"
}

func hostUserQuery(text string) string {
	i := strings.Index(text, userQueryOpen)
	if i < 0 || strings.Contains(text[:i], "</system_notification>") {
		return ""
	}
	rest := text[i+len(userQueryOpen):]
	if j := strings.LastIndex(rest, userQueryClose); j >= 0 {
		rest = rest[:j]
	}
	q := strings.TrimSpace(rest)
	if strings.HasPrefix(q, "A background shell command completed.") || strings.HasPrefix(q, "<summary_request>") {
		return ""
	}
	return q
}

func hostMessageText(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []hostBlock
	if json.Unmarshal(raw, &blocks) != nil {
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
