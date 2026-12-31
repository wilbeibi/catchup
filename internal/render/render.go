// Package render turns the core data types into bytes. Every function is a pure
// transformation from a session value to a Writer: it performs no history lookup
// and makes no decisions about which session to show. There are four output
// modes (clean Markdown, agent Markdown, clean HTML, complete JSON) and three
// views (a full Thread, a Source's metadata, a listing). The Format is a closed
// set, so dispatch is a switch rather than an interface — polymorphism lives at
// the Provider boundary, not here.
//
// Every mode but JSON is text somebody displays, so the session's own strings
// are stripped of terminal control sequences on the way in (see StripControl).
package render

import (
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strconv"

	"github.com/mattn/go-runewidth"
	"github.com/wilbeibi/catchup/internal/session"
)

// Thread renders a full conversation timeline in the requested format.
func Thread(w io.Writer, t session.Thread, f session.Format) error {
	if f != session.FormatJSON {
		t = stripThread(t)
	}
	switch f {
	case session.FormatMarkdown:
		return markdownThread(w, withoutDiagnosticEntries(t))
	case session.FormatAgent:
		return markdownThread(w, t)
	case session.FormatHTML:
		return htmlThread(w, withoutDiagnosticEntries(t))
	case session.FormatJSON:
		return jsonThread(w, t)
	default:
		return fmt.Errorf("render: unsupported format %s", f)
	}
}

// withoutDiagnosticEntries returns the clean human projection. Provider API
// errors and tool failures remain in agent Markdown and JSON as logged facts;
// tool failures also remain here when the thread shows its tool calls.
func withoutDiagnosticEntries(t session.Thread) session.Thread {
	var entries []session.Entry
	removed := false
	toolsShown := slices.Contains(t.Shown, session.KindToolCall)
	for i, e := range t.Entries {
		diagnostic := e.Kind == session.KindStop || e.Kind == session.KindFailure && !toolsShown
		matchingDiagnostic := diagnostic && t.Query != ""
		if matchingDiagnostic {
			start, _ := session.IndexFold(e.Text, t.Query, t.Or...)
			matchingDiagnostic = start >= 0
		}
		if !diagnostic || matchingDiagnostic {
			if removed {
				entries = append(entries, e)
			}
			continue
		}
		if !removed {
			entries = append(entries, t.Entries[:i]...)
			removed = true
		}
	}
	if removed {
		t.Entries = entries
	}
	return t
}

// Meta renders only a session's metadata/frontmatter (the -i view).
func Meta(w io.Writer, s session.Source, f session.Format) error {
	if f != session.FormatJSON {
		s = stripSource(s)
	}
	switch f {
	case session.FormatMarkdown:
		return markdownMeta(w, s)
	case session.FormatHTML:
		return htmlMeta(w, s)
	case session.FormatJSON:
		return jsonMeta(w, s)
	default:
		return fmt.Errorf("render: unsupported format %s", f)
	}
}

// List renders a ranked listing: a plain table by default, or a JSON array
// for scripts. HTML has no listing view; the cli rejects that combination
// before it gets here. provider names the agent every row belongs to, and is
// empty for a cross-agent listing, where each row carries its own.
func List(w io.Writer, provider string, summaries []session.Summary, f session.Format) error {
	return list(w, provider, summaries, f, false)
}

// ListAcrossDirs includes recorded directories so results can be distinguished.
func ListAcrossDirs(w io.Writer, provider string, summaries []session.Summary, f session.Format) error {
	return list(w, provider, summaries, f, true)
}

func list(w io.Writer, provider string, summaries []session.Summary, f session.Format, showDirs bool) error {
	if f != session.FormatJSON {
		summaries = stripSummaries(summaries)
	}
	switch f {
	case session.FormatJSON:
		return jsonList(w, summaries)
	case session.FormatMarkdown:
		return tableList(w, provider, summaries, showDirs)
	default:
		return fmt.Errorf("render: unsupported listing format %s", f)
	}
}

// tableList renders the human listing: columns are "SESSION", "UPDATED", and
// either "TITLE" or, when the listing carried a query, "MATCH". SESSION is the
// selector the reader would retype (claude/3), not the session id, which an
// unqueried listing leaves to --json. A queried rank means nothing without its
// query, so those rows add the id that opens the same session on its own.
// The last column takes whatever width is left, since it is the only one that
// answers "was this the one?"; under a query the passage that matched answers
// that better than a title the reader did not search for, and the title stays
// one --json away. Columns are aligned with
// display-width-aware padding so CJK characters (2 columns each in terminals)
// align correctly.
func tableList(w io.Writer, provider string, summaries []session.Summary, showDirs bool) error {
	if len(summaries) == 0 {
		if provider == "" {
			_, err := fmt.Fprintln(w, "no sessions found")
			return err
		}
		_, err := fmt.Fprintf(w, "no %s sessions found\n", provider)
		return err
	}

	const gutter = 1
	handles := make([]string, len(summaries))
	for i, s := range summaries {
		handles[i] = handle(s, provider)
	}
	ages := make([]string, len(summaries))
	for i, s := range summaries {
		ages[i] = Age(s.UpdatedAt)
	}
	selW := maxWidth("SESSION", handles)
	updW := maxWidth("UPDATED", ages)
	titleW := termWidth(w) - selW - updW - 2*gutter
	if titleW < 15 {
		titleW = 15
	}
	if titleW > 80 {
		titleW = 80
	}

	// Every row of a queried listing carries the passage it matched, so the rows
	// themselves say what the listing was asked.
	last := "TITLE"
	if slices.ContainsFunc(summaries, func(s session.Summary) bool { return s.Match != nil }) {
		last = "MATCH"
	}
	fmt.Fprintf(w, "%s %s %s\n",
		runewidth.FillRight("SESSION", selW),
		runewidth.FillRight("UPDATED", updW),
		last,
	)

	for i, s := range summaries {
		cell := titleCell(s)
		if s.Match != nil {
			cell = matchCell(*s.Match)
			if s.Match.Kind == "title" {
				cell = "title: " + cell
			}
		}
		fmt.Fprintf(w, "%s %s %s\n",
			runewidth.FillRight(handles[i], selW),
			runewidth.FillRight(ages[i], updW),
			runewidth.Truncate(cell, titleW, "…"),
		)
		if id := oneLine(s.Ref.SessionID); s.Match != nil && id != "" {
			fmt.Fprintf(w, "  id: %s\n", id)
		}
		if showDirs && s.Cwd != "" {
			fmt.Fprintf(w, "  dir: %s\n", oneLine(s.Cwd))
		}
		if s.Parent != "" {
			relation := s.Relationship
			if relation == "" {
				relation = "related"
			}
			fmt.Fprintf(w, "  %s of: %s", oneLine(relation), oneLine(s.Parent))
			if s.AgentRole != "" {
				fmt.Fprintf(w, " (%s)", oneLine(s.AgentRole))
			}
			fmt.Fprintln(w)
		}
	}
	return nil
}

// titleCell picks the text for the TITLE column. Providers whose
// agent never named the session fall back to the directory name, which says
// nothing in a listing already scoped to one directory — every row reads the
// same. The session's opening message is what actually tells those rows apart,
// so it stands in.
func titleCell(s session.Summary) string {
	title := oneLine(s.Title)
	if s.Preview == "" {
		return title
	}
	if title == "" || title == filepath.Base(s.Cwd) {
		return oneLine(s.Preview)
	}
	return title
}

// matchCell renders a matched passage for one row: collapsed to a single line,
// with an ellipsis on whichever side the excerpt was cut away from its message.
// The span itself keeps its newlines for --json; only this column loses them.
func matchCell(m session.Match) string {
	text := oneLine(m.Text)
	if m.TruncatedBefore {
		text = "…" + text
	}
	if m.TruncatedAfter {
		text += "…"
	}
	return text
}

// handle is the "<agent>/<rank>" selector that re-selects a listed row on a
// later invocation. A row's own provider wins over the listing's, so a
// cross-agent table labels every row correctly; fallback covers the providers
// whose List leaves Ref.Provider unstamped.
func handle(s session.Summary, provider string) string {
	name := s.Ref.Provider
	if name == "" {
		name = provider
	}
	if name == "" {
		return strconv.Itoa(s.Rank)
	}
	return name + "/" + strconv.Itoa(s.Rank)
}

// maxWidth returns the display width of the widest of a header and its cells.
func maxWidth(header string, cells []string) int {
	m := runewidth.StringWidth(header)
	for _, c := range cells {
		if w := runewidth.StringWidth(c); w > m {
			m = w
		}
	}
	return m
}
