// Package cursor implements session.Provider over Cursor CLI history: one
// directory per chat under <config>/chats/<workspace-hash>/<chatId>/ (config
// resolving $CURSOR_CONFIG_DIR, then $XDG_CONFIG_HOME/cursor, then
// ~/.cursor), holding a meta.json sidecar and the conversation in store.db,
// a SQLite blob store opened through internal/sqlitedb (modernc.org/sqlite,
// already this module's one database dependency).
//
// Format, reverse-engineered from the cursor-agent bundle and live sessions
// on 2026-07-17 (no public source): store.db has blobs(id, data) and
// meta(key, value); meta key "0" is hex-encoded JSON carrying the chat name
// and latestRootBlobId. The root blob is a protobuf whose repeated field 1
// lists 32-byte blob ids in conversation order; each of those blobs is a
// JSON message {role, content} with content a string or an array of typed
// blocks (text, reasoning, tool-call, tool-result). What the user actually
// typed sits inside a <user_query> tag; user messages without one
// (<user_info> environment context, timestamp-only wrappers) are injected
// context, not the user. Messages carry no per-entry timestamps, so entries
// have zero Time and recency comes from meta.json's updatedAtMs.
//
// Ignored by default: system role, successful tool results, reasoning blocks,
// and non-JSON (protobuf bookkeeping) blobs; failed tool results become
// KindFailure and tool calls appear with --show tools. No compaction marker is
// known for this store, so cursor threads never contain KindCompact entries.
package cursor

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/wilbeibi/catchup/internal/grok"
	"github.com/wilbeibi/catchup/internal/session"
	"github.com/wilbeibi/catchup/internal/sqlitedb"
)

// Provider reads Cursor CLI chats and desktop IDE composers.
type Provider struct{}

// New returns a Cursor provider.
func New() *Provider { return &Provider{} }

var _ session.Provider = (*Provider)(nil)

func (p *Provider) Resolve(ctx context.Context, roots session.Roots, id string) (session.Source, error) {
	if id == "" {
		return session.Source{}, fmt.Errorf("cursor: missing session id")
	}
	if strings.HasPrefix(id, "ide:") {
		sources, err := desktopSources(ctx, roots.CursorDesktop, id)
		if err != nil {
			return session.Source{}, err
		}
		if len(sources) > 0 {
			return sources[0], nil
		}
	} else {
		sources, err := p.sources(ctx, roots)
		if err != nil {
			return session.Source{}, err
		}
		for _, src := range sources {
			if src.Ref.SessionID == id {
				return src, nil
			}
		}
		if grokSwitched(roots.Cursor) {
			src, ok, err := grok.ResolveAgentHost(ctx, roots.Grok, id)
			if err != nil {
				return session.Source{}, err
			}
			if ok {
				src.Ref.Provider = session.ProviderCursor
				return src, nil
			}
		}
	}
	return session.Source{}, fmt.Errorf("cursor: no session with id %q", id)
}

func grokSwitched(root string) bool {
	if root == "" {
		return false
	}
	raw, err := os.ReadFile(filepath.Join(root, "grok-switch.json"))
	if err != nil {
		return false
	}
	var s struct {
		State string `json:"state"`
	}
	return json.Unmarshal(raw, &s) == nil && s.State == "active"
}

func (p *Provider) sources(ctx context.Context, roots session.Roots) ([]session.Source, error) {
	dirs, err := chatDirs(roots.Cursor)
	if err != nil {
		return nil, err
	}
	sources, err := desktopSources(ctx, roots.CursorDesktop, "")
	if err != nil && (len(dirs) == 0 || ctx.Err() != nil) {
		return nil, err
	}
	for _, d := range dirs {
		src := newSource(d)
		if err != nil {
			src.Warnings = append(src.Warnings, fmt.Sprintf("Cursor IDE sessions omitted: %v", err))
		}
		sources = append(sources, src)
	}
	sort.SliceStable(sources, func(i, j int) bool { return sources[i].UpdatedAt.After(sources[j].UpdatedAt) })
	return sources, nil
}

func (p *Provider) Read(ctx context.Context, src session.Source) (session.Thread, error) {
	if src.Path == "" {
		return session.Thread{}, errors.New("cursor: source has no path")
	}
	if strings.HasPrefix(src.Ref.SessionID, "ide:") {
		return readDesktop(ctx, src)
	}
	if grok.IsAgentHost(src) {
		return grok.ReadAgentHost(ctx, src)
	}
	return readThread(src)
}

func (p *Provider) List(ctx context.Context, roots session.Roots, opts session.ListOptions) ([]session.Summary, error) {
	sources, err := p.sources(ctx, roots)
	if err != nil {
		return nil, err
	}
	limit := opts.EffectiveLimit()
	out := make([]session.Summary, 0, limit)
	for _, src := range sources {
		if len(out) >= limit {
			break
		}
		// Source metadata answers the cwd filter before reading the timeline.
		if !opts.MatchesCwd(src.Metadata["cwd"]) {
			continue
		}
		t, err := p.Read(ctx, src)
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

// --- enumeration ------------------------------------------------------------

type chatDir struct {
	path string // the chat directory itself
	meta metaJSON
	mod  time.Time
}

// metaJSON is the cheap sidecar cursor maintains beside store.db. The chat id
// is not in it; the directory name is the id.
type metaJSON struct {
	CreatedAtMs     int64  `json:"createdAtMs"`
	UpdatedAtMs     int64  `json:"updatedAtMs"`
	Cwd             string `json:"cwd"`
	HasConversation bool   `json:"hasConversation"`
}

// chatDirs returns every chat directory under <root>/chats, newest first;
// chats that never held a conversation are skipped.
func chatDirs(root string) ([]chatDir, error) {
	base := filepath.Join(root, "chats")
	wss, err := os.ReadDir(base)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var dirs []chatDir
	for _, ws := range wss {
		if !ws.IsDir() {
			continue
		}
		ents, err := os.ReadDir(filepath.Join(base, ws.Name()))
		if err != nil {
			continue
		}
		for _, ent := range ents {
			if !ent.IsDir() {
				continue
			}
			path := filepath.Join(base, ws.Name(), ent.Name())
			d, ok := readMetaJSON(path)
			if !ok {
				continue
			}
			dirs = append(dirs, d)
		}
	}
	sort.Slice(dirs, func(i, j int) bool { return dirs[i].mod.After(dirs[j].mod) })
	return dirs, nil
}

func readMetaJSON(dir string) (chatDir, bool) {
	raw, err := os.ReadFile(filepath.Join(dir, "meta.json"))
	if err != nil {
		return chatDir{}, false
	}
	var meta metaJSON
	if json.Unmarshal(raw, &meta) != nil || !meta.HasConversation {
		return chatDir{}, false
	}
	mod := time.Time{}
	if meta.UpdatedAtMs > 0 {
		mod = time.UnixMilli(meta.UpdatedAtMs)
	} else if meta.CreatedAtMs > 0 {
		mod = time.UnixMilli(meta.CreatedAtMs)
	}
	return chatDir{path: dir, meta: meta, mod: mod}, true
}

func newSource(d chatDir) session.Source {
	meta := map[string]string{}
	if d.meta.Cwd != "" {
		meta["cwd"] = d.meta.Cwd
	}
	return session.Source{
		Ref:       session.Ref{Provider: session.ProviderCursor, SessionID: filepath.Base(d.path)},
		Path:      d.path,
		UpdatedAt: d.mod,
		Metadata:  meta,
	}
}

// --- parsing ----------------------------------------------------------------

// storeMeta is the JSON hex-encoded under meta key "0" in store.db.
type storeMeta struct {
	Name             string `json:"name"`
	LatestRootBlobID string `json:"latestRootBlobId"`
}

func readThread(src session.Source) (session.Thread, error) {
	db, err := sqlitedb.Open(filepath.Join(src.Path, "store.db"))
	if err != nil {
		return session.Thread{}, fmt.Errorf("cursor: %w", err)
	}
	defer db.Close()

	meta, err := readStoreMeta(db)
	if err != nil {
		return session.Thread{}, fmt.Errorf("cursor: %s: %w", src.Path, err)
	}
	if title := strings.TrimSpace(meta.Name); title != "" && title != "New Agent" {
		src.Metadata["title"] = title
	}

	var warnings []string
	root, err := readBlob(db, meta.LatestRootBlobID)
	if err != nil {
		return session.Thread{Source: src, Warnings: []string{"conversation root blob missing"}}, nil
	}
	var entries []session.Entry
	var bs grok.BlobStream
	for _, id := range rootBlobIDs(root) {
		data, err := readBlob(db, id)
		if err != nil {
			warnings = append(warnings, "skipped a missing message blob")
			continue
		}
		if _, ok := bs.Append(data, &entries); !ok {
			warnings = append(warnings, "skipped a malformed message blob")
		}
	}
	return session.Thread{Source: src, Entries: entries, Warnings: warnings}, nil
}

func readStoreMeta(db *sql.DB) (storeMeta, error) {
	var hexValue string
	if err := db.QueryRow(`SELECT value FROM meta WHERE key = '0'`).Scan(&hexValue); err != nil {
		return storeMeta{}, fmt.Errorf("no chat metadata: %w", err)
	}
	raw, err := hex.DecodeString(hexValue)
	if err != nil {
		return storeMeta{}, fmt.Errorf("malformed chat metadata: %w", err)
	}
	var meta storeMeta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return storeMeta{}, fmt.Errorf("malformed chat metadata: %w", err)
	}
	return meta, nil
}

func readBlob(db *sql.DB, id string) ([]byte, error) {
	var data []byte
	err := db.QueryRow(`SELECT data FROM blobs WHERE id = ?`, id).Scan(&data)
	return data, err
}

func rootBlobIDs(root []byte) []string { return grok.RootBlobIDs(root) }
