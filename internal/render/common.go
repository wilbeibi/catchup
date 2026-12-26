package render

import (
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/wilbeibi/catchup/internal/session"
	"golang.org/x/term"
)

// tsHuman shows the viewer's local clock with an explicit UTC offset.
const tsHuman = "2006-01-02 15:04 -07:00"

// dateHuman is the calendar-only spelling listings use once a session is old
// enough that the time of day says nothing.
const dateHuman = "2006-01-02"

// timeNow is the clock the relative ages are measured against; a var so tests
// can pin "now" and assert exact cells.
var timeNow = time.Now

// Age renders a recent timestamp as a relative age and an old one as a plain
// date. The cutoff is a week — past that, "9d ago" is arithmetic, not an
// answer.
func Age(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := timeNow().Sub(t)
	switch {
	case d < time.Minute: // includes clock skew: a stamp from a machine running ahead
		return "just now"
	case d < time.Hour:
		return strconv.Itoa(int(d.Minutes())) + "m ago"
	case d < 24*time.Hour:
		return strconv.Itoa(int(d.Hours())) + "h ago"
	case d < 7*24*time.Hour:
		return strconv.Itoa(int(d.Hours()/24)) + "d ago"
	default:
		return t.Local().Format(dateHuman)
	}
}

// kv is an ordered key/value pair for descriptive output (frontmatter, tables).
type kv struct{ Key, Val string }

// metaOrder is the preferred display order for known metadata keys. Providers
// normalize onto these names; anything else is shown afterward, alphabetically.
var metaOrder = []string{"title", "cwd", "branch", "model", "model_provider", "cli_version", "agent", "parent"}

// header projects a Source into ordered display pairs: structural fields first,
// then known metadata in metaOrder, then any remaining metadata sorted. This is
// the single definition of "how a session describes itself" shared by the
// Markdown frontmatter and the HTML header.
func header(src session.Source) []kv {
	pairs := []kv{{"agent", src.Ref.Provider}}
	if src.Ref.SessionID != "" {
		pairs = append(pairs, kv{"session", src.Ref.SessionID})
	}
	if !src.UpdatedAt.IsZero() {
		pairs = append(pairs, kv{"updated", src.UpdatedAt.Local().Format(time.RFC3339)})
	}
	if src.Path != "" {
		pairs = append(pairs, kv{"path", src.Path})
	}

	seen := make(map[string]bool, len(metaOrder))
	for _, k := range metaOrder {
		if v := src.Metadata[k]; v != "" {
			pairs = append(pairs, kv{k, v})
			seen[k] = true
		}
	}
	rest := make([]string, 0, len(src.Metadata))
	for k, v := range src.Metadata {
		if v != "" && !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		pairs = append(pairs, kv{k, src.Metadata[k]})
	}
	return pairs
}

// entryLabel is the short role/kind tag shown for a timeline entry. A failure
// names its tool — "failure: Bash" — because the exit status alone says
// nothing about what was tried.
func entryLabel(e session.Entry) string {
	switch {
	case e.Kind == session.KindCompact:
		return "compact"
	case e.Kind == session.KindBranch:
		return "branch"
	case e.Kind == session.KindRecap:
		return "recap"
	case e.Kind == session.KindFailure:
		if e.Tool == "" {
			return "failure"
		}
		return "failure: " + e.Tool
	case e.Kind == session.KindStop:
		return "stop: " + e.Reason
	case e.Kind == session.KindToolCall:
		return "call: " + e.Tool
	case e.Role != "":
		return e.Role
	default:
		return "message"
	}
}

// oneLine collapses all runs of whitespace (including newlines) into single
// spaces, for previews and table cells.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// termWidth returns the terminal width in characters for the given writer.
func termWidth(w io.Writer) int {
	if f, ok := w.(*os.File); ok {
		if width, _, err := term.GetSize(int(f.Fd())); err == nil && width > 0 {
			return width
		}
	}
	if s := os.Getenv("COLUMNS"); s != "" {
		if w, err := strconv.Atoi(s); err == nil && w > 0 {
			return w
		}
	}
	return 80
}
