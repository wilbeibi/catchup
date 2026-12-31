// Package session defines the vocabulary shared by every layer of the tool: the
// data types that describe a located agent session, and the Provider interface
// that maps a user's request onto one of those sessions.
//
// This package performs no I/O and knows nothing about the CLI or about output
// formats. The provider packages (one per agent under internal/) implement
// Provider against real history on disk; the cli layer turns user input into a
// request and hands the result to the renderer (internal/render). Keeping the
// nouns here, with only pure projections over them, is what lets the other
// layers stay independent of one another.
package session

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"time"
)

// Provider names. These are the only legal first segment of a target and the
// keys of the provider registry.
const (
	ProviderAmp      = "amp"
	ProviderCodex    = "codex"
	ProviderClaude   = "claude"
	ProviderAgy      = "agy" // Antigravity CLI
	ProviderOpenCode = "opencode"
	ProviderPiAgent  = "pi-agent"
	ProviderCline    = "cline"
	ProviderCursor   = "cursor"   // Cursor CLI and desktop IDE
	ProviderZCode    = "zcode"    // ZCode (Z.ai) desktop agent
	ProviderDeepSeek = "deepseek" // DeepSeek Harness (dsh)
	ProviderCopilot  = "copilot"  // GitHub Copilot CLI
	ProviderGrokBot  = "grokbot"  // Grok Bot desktop cache
	ProviderGrok     = "grok"     // Grok Build (xAI's grok CLI)
)

// Providers lists every provider name, in the order catchup documents them.
// Prose that names the agents — the help text, README, SKILL.md — is written
// by hand and checked against this; machine-read lists build from it.
var Providers = []string{
	ProviderAmp, ProviderCodex, ProviderClaude, ProviderAgy, ProviderCline, ProviderCopilot,
	ProviderCursor, ProviderDeepSeek, ProviderGrok, ProviderGrokBot, ProviderOpenCode,
	ProviderPiAgent, ProviderZCode,
}

// Entry kinds and message roles. Providers normalize their own wire formats
// onto these so the renderer never sees provider-specific strings.
//
// KindCompact marks a compaction seam: the context before it was replaced by
// the entry's text (when the agent's log records the summary at all).
// KindBranch is a summary of an abandoned conversation branch; it truncates
// nothing, so code that cuts at compaction seams must leave it alone.
// KindRecap is a status note the agent wrote on its own while the user was away.
// It is not a reply, and later turns can overtake it.
// KindFailure is a tool result the agent's own log marks failed — the world
// saying no to something the assistant tried. Successful tool results never
// become Entries, since the assistant's next words already carry what they
// said, except the user's reply to a question the agent asked: see Answer.
// KindStop is a provider-reported API error, not something the assistant said.
// KindToolCall is a call the assistant made: Tool names it and Input carries
// its arguments. It is an optional kind, shown only on request (Thread.Visible).
const (
	KindMessage  = "message"
	KindCompact  = "compact"
	KindBranch   = "branch"
	KindRecap    = "recap"
	KindFailure  = "failure"
	KindStop     = "stop"
	KindToolCall = "tool_call"

	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool" // the speaker of a KindFailure entry
)

// Ref identifies one conversation within one provider. It is the stable handle
// that survives across runs: SessionID is provider-local, optionally namespaced
// by storage surface; it is the value a user passes to --id.
type Ref struct {
	Provider  string
	SessionID string
}

// Target is the structured form of a user's selection request, produced by the
// CLI parser. Exactly one selection mode is active, in this precedence:
//
//	SessionID != "" : the exact session (the --id escape hatch)
//	Rank > 0        : the Rank-th row of the current listing (1-based)
//	otherwise       : the newest session
//
// Query narrows the listing that Rank indexes into. On an exact read it
// filters the selected session's exchanges.
type Target struct {
	Provider  string
	Rank      int
	SessionID string
	Query     string
	Or        []string
}

// Roots are the resolved on-disk locations of each provider's history. An empty
// field means the provider default was not overridden; ResolveRoots always
// fills every field with an absolute path.
type Roots struct {
	Amp           string
	Codex         string
	Claude        string
	Agy           string
	OpenCode      string
	PiAgent       string
	Cline         string
	GrokBot       string
	CursorDesktop string
	Cursor        string
	ZCode         string
	DeepSeek      string
	Copilot       string
	Grok          string
}

// Source is a located session: enough to read it and to describe it in a
// listing without yet parsing its full timeline. Metadata is deliberately
// string-to-string so structured payloads cannot hide in it.
type Source struct {
	Ref       Ref
	Path      string
	UpdatedAt time.Time
	Metadata  map[string]string
	Warnings  []string
}

// Entry is one visible item on the conversation timeline. Kind is KindMessage,
// KindCompact, KindBranch, KindRecap, KindFailure, KindStop, or KindToolCall; for
// messages, Role is RoleUser or RoleAssistant. Successful tool results (bar Answer), reasoning,
// and bookkeeping never become Entries; a tool result the log marks failed does,
// as a KindFailure whose Text is what came back. Provider API errors become
// KindStop entries so their text cannot be mistaken for assistant speech.
type Entry struct {
	Kind string
	Role string
	Text string
	Time time.Time

	// Tool and Input are set only on KindFailure and KindToolCall entries: the
	// provider's own name for the tool that was called, and what it was asked to
	// do. Input is the JSON value from the provider so JSON output stays
	// structured; text renderers choose their own human-readable projection.
	Tool  string
	Input string
	// Reason is the provider's error code for a KindStop entry.
	Reason string

	// MidTurn marks a user message sent inside a running exchange: a remark typed
	// while the agent worked, or the reply to its question. Such a message does
	// not begin an exchange, so --last never cuts one off from its request. Only
	// logs that tell the two apart set it.
	MidTurn bool

	// Retained marks an entry that sits before a compaction seam and that the
	// agent's own log says survived it: the model still held this turn verbatim
	// afterwards. Only the providers whose logs record the replaced context set
	// it, and only for the last compaction in a session. It carries no meaning
	// on its own — --since-compact reads it, and no renderer shows it.
	Retained bool
}

// Failure builds the entry for a tool result the provider marked failed. All
// providers go through it, so Kind, Role, and the JSON input invariant are
// paired in one place.
func Failure(tool string, input json.RawMessage, text string, at time.Time) Entry {
	return Entry{
		Kind: KindFailure, Role: RoleTool, Tool: tool,
		Input: compactInput(input), Text: text, Time: at,
	}
}

// Answer builds the user turn for a reply to the agent's question tool. Logs
// file it as one more successful tool result, but the words are the user's
// decision. input is the call's arguments: a question the reply does not repeat
// goes ahead of it, since some logs record only the choice.
func Answer(input json.RawMessage, reply string, at time.Time) Entry {
	type question struct {
		Question string `json:"question"`
	}
	var call struct {
		question
		Questions []question `json:"questions"`
	}
	json.Unmarshal(input, &call)
	var lines []string
	for _, q := range append(call.Questions, call.question) {
		if !strings.Contains(reply, q.Question) {
			lines = append(lines, q.Question)
		}
	}
	return Entry{Kind: KindMessage, Role: RoleUser, Text: strings.Join(append(lines, reply), "\n"), Time: at, MidTurn: true}
}

// ToolCall builds the entry for a call the assistant made. Unlike Failure it
// keeps valid JSON input as written, not compacted: a query matches the input,
// and the listing prefilter answers from the session's bytes, which hold ": 1"
// where compact JSON would hold ":1". Other input degrades as Failure's does.
// The text stays empty: the input is what a reader and a query see.
func ToolCall(tool string, input json.RawMessage, at time.Time) Entry {
	raw := bytes.TrimSpace(input)
	in := string(raw)
	if in == "null" || !json.Valid(raw) {
		in = compactInput(raw)
	}
	return Entry{Kind: KindToolCall, Tool: tool, Input: in, Time: at}
}

// compactInput preserves a provider's structured call input as valid compact
// JSON. A malformed value degrades to a JSON string instead of making the
// renderer's JSON document invalid.
func compactInput(raw json.RawMessage) string {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || string(raw) == "null" {
		return ""
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		encoded, _ := json.Marshal(string(raw))
		return string(encoded)
	}
	return buf.String()
}

// InputText is the faithful reading of Input for text output. Objects and
// arrays stay JSON so a receiving agent keeps field names, argv, and
// other structure; a scalar JSON string is shown without its encoding quotes.
func (e Entry) InputText() string {
	if e.Input == "" {
		return ""
	}
	var s string
	if json.Unmarshal([]byte(e.Input), &s) == nil {
		return s
	}
	return e.Input
}

// StartsTurn reports whether e begins an exchange: a user message that is not
// part of one already running.
func (e Entry) StartsTurn() bool {
	return e.Kind == KindMessage && e.Role == RoleUser && !e.MidTurn
}

// Thread is a fully read session: its Source plus the ordered, visible
// timeline. Warnings collects anything skipped or recovered during reading that
// a user might want to know about (truncated records, unknown content types).
type Thread struct {
	Source   Source
	Entries  []Entry
	Warnings []string

	// Excerpt, when set, says the Entries are a slice of a larger session and
	// which part: a reader that is handed turns 4-6 of 42 must not read them
	// as the whole conversation. Only a keyword-located read sets it; every
	// other trim (--last, --since-compact) names itself in the command, while
	// this one's shape depends on where the matches fell.
	Excerpt string

	// Query and Or are the literals that produced Excerpt. Renderers use it to keep a
	// matching failure visible in otherwise-clean human output; agent and JSON
	// output retain every failure in the selected turns regardless.
	Query string
	Or    []string

	// Shown is the optional kinds Visible kept. Renderers use it the way they
	// use Query: shown tool calls keep their failures in human output too.
	Shown []string
}

// optionalKinds are recorded by the providers that can read them but shown
// only on request, so a view that asks for none of them reads exactly as it
// did before they were recorded.
var optionalKinds = []string{KindToolCall}

// Visible returns t without the optional entries show does not name. It is the
// one place they are hidden: callers apply it straight after reading a thread,
// before anything trims, searches, or counts its entries.
func (t Thread) Visible(show []string) Thread {
	hidden := func(e Entry) bool {
		return slices.Contains(optionalKinds, e.Kind) && !slices.Contains(show, e.Kind)
	}
	if slices.ContainsFunc(t.Entries, hidden) {
		t.Entries = slices.DeleteFunc(slices.Clone(t.Entries), hidden)
	}
	t.Shown = show
	return t
}

// searchText is what a keyword query is matched against in one entry: its
// text, or a tool call's input.
func (e Entry) searchText() string {
	if e.Kind == KindToolCall {
		return e.InputText()
	}
	return e.Text
}

// Preview returns the thread's first user message, or failing that its first
// non-empty entry: the one-line hook a listing shows for the session.
func (t Thread) Preview() string {
	for _, e := range t.Entries {
		if e.Kind == KindMessage && e.Role == RoleUser && e.Text != "" {
			return e.Text
		}
	}
	for _, e := range t.Entries {
		if e.Text != "" {
			return e.Text
		}
	}
	return ""
}

// ParseTime parses an RFC 3339 timestamp, returning the zero time for an
// empty or malformed string. Provider files record times as RFC 3339 strings
// and a missing one is not an error.
func ParseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// VisibleText returns every entry's text joined by newlines.
func (t Thread) VisibleText() string {
	var b strings.Builder
	for _, e := range t.Entries {
		b.WriteString(e.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// Summary projects session metadata and a preview into a listing row.
// Database providers can fetch just the preview for an unfiltered listing.
func (src Source) Summary(preview string) Summary {
	return Summary{
		Ref:          src.Ref,
		UpdatedAt:    src.UpdatedAt,
		Title:        src.Metadata["title"],
		Cwd:          src.Metadata["cwd"],
		Preview:      preview,
		Parent:       src.Metadata["parent"],
		Relationship: src.Metadata["relationship"],
		AgentRole:    src.Metadata["agent_role"],
	}
}

// Summary is one row of a listing: a Source projected for display, carrying the
// 1-based Rank that will re-select it on a later invocation.
type Summary struct {
	Ref          Ref
	Rank         int
	UpdatedAt    time.Time
	Title        string
	Cwd          string
	Preview      string
	Parent       string
	Relationship string
	AgentRole    string

	// Match is the passage that satisfied the listing's keyword query, and is nil
	// for a listing that carried none. It stands beside Preview rather than
	// replacing it: Preview is always the session's opening message, whether or
	// not anything was searched for.
	Match *Match
}

// DefaultListLimit is the row cap a listing falls back to when the caller sets
// no limit.
const DefaultListLimit = 20

// ListOptions controls listing and rank resolution. Query and Or match any
// literal, case-insensitively, over visible text and supported native titles. Cwd filters to sessions whose
// working directory matches exactly; empty means no directory filter. Limit caps
// the number of rows; zero means DefaultListLimit applies.
type ListOptions struct {
	Query   string
	Or      []string
	Cwd     string
	RealCwd string // Cwd with symlinks resolved, when that differs; see ResolveLinks
	Limit   int
	Show    []string // optional entry kinds a listing keeps; see Thread.Visible
}

// EffectiveLimit returns Limit, or DefaultListLimit when Limit is unset.
func (o ListOptions) EffectiveLimit() int {
	if o.Limit <= 0 {
		return DefaultListLimit
	}
	return o.Limit
}

// Provider maps a user's request onto a concrete session for one agent tool.
// The three methods are orthogonal on purpose: Resolve only locates a Source,
// Read only parses one Source into a Thread, and List only enumerates Sources
// for display. Rank-based selection is the same List-then-Resolve composition
// for every provider, so it lives once at the call site (cli) instead of here.
// Implementations touch the filesystem or a database; none of them format
// output.
type Provider interface {
	// Resolve looks up one exact, non-empty session id. List defines recency.
	Resolve(ctx context.Context, roots Roots, id string) (Source, error)

	// Read parses a located Source into its visible timeline. Read may
	// enrich src.Metadata in place with facts found only in the transcript
	// (model, title); callers must not hand it a Source whose Metadata they
	// share elsewhere.
	Read(ctx context.Context, src Source) (Thread, error)

	// List enumerates sessions newest-first, filtered and capped by opts.
	List(ctx context.Context, roots Roots, opts ListOptions) ([]Summary, error)
}

// Format selects an output mode for the renderer. Agent is detailed Markdown;
// Markdown and HTML are clean human views, while JSON is the complete
// structured projection.
type Format int

const (
	FormatMarkdown Format = iota // clean YAML frontmatter + numbered timeline (default)
	FormatAgent                  // detailed Markdown for an LLM agent
	FormatHTML                   // clean self-contained HTML, inline CSS, no JavaScript
	FormatJSON                   // complete structured Thread/Source as JSON
)

// String returns the canonical lowercase name of the format.
func (f Format) String() string {
	switch f {
	case FormatMarkdown:
		return "markdown"
	case FormatAgent:
		return "agent"
	case FormatHTML:
		return "html"
	case FormatJSON:
		return "json"
	default:
		return "unknown"
	}
}
