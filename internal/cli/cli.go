// Package cli is the wiring layer. It parses argv into a Command, dispatches to
// the selected Provider, and hands the result to the renderer. It owns no
// formatting and no history-reading logic of its own — it only sequences the
// other layers. The pipeline reads top to bottom: parse, locate, read, render.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/wilbeibi/catchup/internal/agy"
	"github.com/wilbeibi/catchup/internal/amp"
	"github.com/wilbeibi/catchup/internal/claude"
	"github.com/wilbeibi/catchup/internal/cline"
	"github.com/wilbeibi/catchup/internal/codex"
	"github.com/wilbeibi/catchup/internal/copilot"
	"github.com/wilbeibi/catchup/internal/cursor"
	"github.com/wilbeibi/catchup/internal/deepseek"
	"github.com/wilbeibi/catchup/internal/grok"
	"github.com/wilbeibi/catchup/internal/grokbot"
	"github.com/wilbeibi/catchup/internal/opencode"
	"github.com/wilbeibi/catchup/internal/piagent"
	"github.com/wilbeibi/catchup/internal/render"
	"github.com/wilbeibi/catchup/internal/session"
	"github.com/wilbeibi/catchup/internal/zcode"
)

const helpText = `Usage: catchup [agent[/<rank>]] [flags]        read a past session
       catchup fork [agent] [--into <agent>]   continue one
       catchup fork --into <agent> --from <file | - | url>
       catchup install-skill [agent]

Agents: amp, codex, claude (cc), agy (Antigravity), cline, copilot, cursor, deepseek (dsh),
grok, grokbot, opencode, pi-agent, zcode
Omit the agent to use whichever has the newest session here. Bare ` + "`catchup`" + `
prints that session in full, as Markdown. The flags refine three things:
which session, how much of it, and as what.

RECAP — how much of the session (default: all of it)
  --since-compact     what the agent resumed with after compacting
  --last <N>          just the last N exchanges
  --full              oversized messages whole, not clamped
  --show tools        the agent's tool calls (agy, claude, codex, cursor, grok,
                      pi-agent) and failures too; -q then searches the calls
  -i, --info          metadata only, no messages

FIND — which session (default: newest here)
  --list              list recent sessions here, across every agent
  -q, --query <text>  search for a word or an exact phrase (implies --list);
                      with --id or a rank, read the exchanges holding it
  <agent>/<rank>      the Nth newest, e.g. codex/3; with -q, the Nth match
  --id <id>           an exact session id
  --all-dirs          search sessions across all directories
  --dir <path>        sessions from another directory, not the cwd
  -n, --limit <N>     cap the listing (default 20)

HAND OFF — continue the work
  fork [agent]        native resume, full state
  --into <agent>      seed a different agent with the transcript; the same
                      agent, with --last/--since-compact, restarts it clean
  --from <src>        with --into: seed from a file, - (stdin), or http(s) URL
                      Devin session URLs require DEVIN_API_KEY (org service key)
  --model <name>      launch it on a specific model, e.g. a cheaper one
                      (the target agent's own model name, passed as-is)

OUTPUT — as what (default: Markdown)
  --md, --markdown    clean Markdown for people (the default)
  --agent             detailed Markdown for an LLM, with failures and API stops
  --json              JSON for scripts (never clamped)
  --html              a clean self-contained page for people

Meta: --version (print version; names a newer release when your terminal
      is watching — CATCHUP_NO_UPDATE_CHECK=1 turns that off) · -h, --help
      --skill (print the manual written for agents)

Examples:
  catchup claude --since-compact       recover a Claude session after compaction
  catchup codex -q "deploy"            find the Codex session about deploys
  catchup codex/3                      read the 3rd most recent Codex session
  catchup codex/3 -q "deploy"          the 3rd match, just its deploy exchanges
  catchup claude --dir ~/src/proj      latest session from another directory
  catchup claude --agent --last 20     detailed context for an LLM agent
  catchup fork --into codex            hand the newest session here to Codex
  catchup fork claude --into codex --model gpt-5.6   ...on a specific model
  catchup fork claude --into claude --since-compact  ...clean, same agent
  catchup fork --into claude --from handoff.md       ...from a saved transcript
  catchup install-skill                install the SKILL.md for every agent

Recipes — stdout is the wire format, so pipes and files are the transport:
  catchup claude | rg -C3 "deploy"      search inside a session
  catchup claude --html > session.html  share a session as a page
  ssh box catchup codex --dir /srv/proj --last 20
                                        read another machine's session; ssh
                                        starts in its home, so name the project
  catchup codex --agent > handoff.md    agent context travels by anything — scp,
                                        wormhole, S3, Dropbox, a paste
  catchup fork --into claude --from handoff.md
                                        ...and this is the receiving end: seed
                                        any agent from a file, URL, or stdin
  ssh -n box catchup codex --dir /srv/proj --agent |
    catchup fork --into claude --from -
                                        another machine's session, no file
  git worktree add ../fix && cd ../fix && catchup fork claude --dir ~/src/proj
                                        continue a session without two agents
                                        editing one tree
`

// Run executes one invocation. current maps a provider name to the id of the
// session we are running inside, when that agent injects one (see
// session.ResolveCurrent); it lets the default selection target the live
// session exactly rather than guessing by recency. skillDirs maps a provider
// name to its global Agent Skills directory (see session.ResolveSkillDirs)
// and skillMD is the manual --skill prints; install-skill writes a stub that
// points at it. version is the stamped build version that --version reports.
func Run(ctx context.Context, args []string, roots session.Roots, current map[string]string, skillDirs map[string]string, skillMD []byte, version, cwd string, stdin io.Reader, stdout, stderr io.Writer) error {
	cmd, err := Parse(args)
	if err != nil {
		return err
	}

	if cmd.Help {
		fmt.Fprint(stdout, helpText)
		return nil
	}
	if cmd.Version {
		fmt.Fprintln(stdout, "catchup", version)
		noticeUpdate(ctx, version, isTerminal(stdout) && isTerminal(stderr), stderr)
		return nil
	}

	if cmd.Skill {
		_, err := stdout.Write(skillMD)
		return err
	}

	if cmd.Action != "install-skill" {
		warnFullSkill(skillDirs, stderr)
	}

	// The directory a launched agent starts in, captured before --dir moves
	// the selection: --dir points the search elsewhere, never the launch, so
	// a file-channel seed still lands in the workspace the agent wakes up in
	launchDir := cwd

	// --dir overrides the directory that scopes every selection below —
	// reads, listings, and fork sources alike. It also outranks an injected
	// current-session id: pointing at another directory means pointing away
	// from the session this process is sitting in.
	//
	// Resolved to an absolute path because that is the only form the session
	// stores hold: agents record an absolute cwd, so --dir . or --dir ../sib
	// would compare against nothing and silently list zero sessions.
	if cmd.Dir != "" {
		dir, err := filepath.Abs(expandTilde(cmd.Dir))
		if err != nil {
			return fmt.Errorf("--dir %s: %w", cmd.Dir, err)
		}
		cwd = dir
		current = nil
	}

	if cmd.AllDirs {
		cwd, current = "", nil
	}

	if cmd.Action == "fork" {
		if cmd.From != "" {
			return forkFrom(ctx, cmd, launchDir, stdin, stdout, stderr)
		}
		src, ok, err := locateForkSource(ctx, roots, cmd, cwd, stdout, stderr)
		if err != nil {
			return err
		}
		if !ok {
			return nil // several query matches: the listing printed is the answer
		}
		// Announced before the transcript read, early enough to interrupt.
		announceFork(stderr, src, cmd.Into)
		if cmd.Into != "" {
			return forkInto(ctx, src, cmd, launchDir, stdin, stdout, stderr)
		}
		return runFork(ctx, src, cmd.Model, stdin, stdout, stderr)
	}

	if cmd.Action == "install-skill" {
		return installSkill(cmd.Target.Provider, skillDirs, skillMD, stdout)
	}

	// A listing with no agent named spans every agent; the table's handles
	// carry the agent name, so its rows stay selectable.
	if cmd.Target.Provider == "" && cmd.List {
		return listAcross(ctx, roots, cmd, cwd, stdout, stderr)
	}

	// With no agent named, the agent owning the newest session in cwd is the
	// target; the normal locate below then re-selects within that provider, so
	// -q and the trims all work against the detected agent.
	if cmd.Target.Provider == "" {
		src, err := newestAcross(ctx, roots, cwd)
		if err != nil {
			return err
		}
		cmd.Target.Provider = src.Ref.Provider
	}

	prov, err := selectProvider(cmd.Target.Provider)
	if err != nil {
		return err
	}

	if cmd.List {
		opts := session.ListOptions{Query: cmd.Target.Query, Cwd: cwd, RealCwd: session.ResolveLinks(cwd), Limit: cmd.Limit, Show: cmd.Show}
		summaries, err := prov.List(ctx, roots, opts)
		if err != nil {
			return err
		}
		if len(summaries) == 0 {
			hintWiderSearch(stderr, cmd, cwd)
		}
		if cmd.AllDirs {
			return render.ListAcrossDirs(stdout, cmd.Target.Provider, summaries, cmd.Format)
		}
		return render.List(stdout, cmd.Target.Provider, summaries, cmd.Format)
	}

	src, err := locate(ctx, prov, roots, cmd, cwd, current)
	if err != nil {
		return err
	}

	if cmd.MetaOnly {
		return render.Meta(stdout, src, cmd.Format)
	}

	thread, err := prov.Read(ctx, src)
	if err != nil {
		return err
	}
	thread = visible(thread, cmd.Show, stderr)
	// A query that reached a read has already picked the session; here it picks
	// the part of it. Rank resolution filtered on the same predicate, so only
	// --id, which bypasses the filter, can reach a session that does not hold
	// the word.
	query := cmd.Target.Query
	if query != "" {
		hits := session.ListOptions{Query: query}.MatchedEntries(thread)
		if len(hits) == 0 && !thread.MatchesTitle(query) {
			return fmt.Errorf("no %q in %s %s; drop -q to read the session whole",
				query, src.Ref.Provider, src.Ref.SessionID)
		}
		thread = turnsAround(thread, hits, aroundContext, query)
	}
	if cmd.SinceCompact {
		thread = sinceCompact(thread)
	}
	if cmd.LastN > 0 {
		thread = lastTurns(thread, cmd.LastN)
	}
	if !cmd.Full && cmd.Format != session.FormatJSON {
		thread = clampEntries(thread, query)
	}
	return render.Thread(stdout, thread, cmd.Format)
}

// listAcross renders one time-ordered table spanning every provider's cwd
// listing. Ranks stay per-agent — claude/2 selects the same session here as it
// does in catchup claude --list — so only row order is merged, never the
// numbering.
func listAcross(ctx context.Context, roots session.Roots, cmd Command, cwd string, stdout, stderr io.Writer) error {
	opts := session.ListOptions{Query: cmd.Target.Query, Cwd: cwd, RealCwd: session.ResolveLinks(cwd), Limit: cmd.Limit, Show: cmd.Show}
	var merged []session.Summary
	for _, name := range session.Providers {
		prov, _ := selectProvider(name) // session.Providers is the closed set selectProvider switches on
		sums, err := prov.List(ctx, roots, opts)
		if err != nil {
			// A store that cannot be read means missing rows, not a failed
			// listing: say so and show what the other agents have.
			fmt.Fprintf(stderr, "catchup: %s sessions omitted: %v\n", name, err)
			continue
		}
		for _, s := range sums {
			if s.Ref.Provider == "" {
				s.Ref.Provider = name
			}
			merged = append(merged, s)
		}
	}
	sort.SliceStable(merged, func(i, j int) bool { return merged[i].UpdatedAt.After(merged[j].UpdatedAt) })
	if len(merged) > cmd.Limit {
		merged = merged[:cmd.Limit]
	}
	// Nothing at all in this directory is a diagnosis, not an empty table:
	// newestAcross's error names where each agent's sessions actually are. A
	// query finding nothing is just a query finding nothing.
	if len(merged) == 0 && cmd.Target.Query == "" {
		if _, err := newestAcross(ctx, roots, cwd); err != nil {
			if cmd.Format != session.FormatJSON {
				return err
			}
			fmt.Fprintln(stderr, "catchup:", err)
		}
	}
	if len(merged) == 0 {
		hintWiderSearch(stderr, cmd, cwd)
	}
	if cmd.AllDirs {
		return render.ListAcrossDirs(stdout, "", merged, cmd.Format)
	}
	return render.List(stdout, "", merged, cmd.Format)
}

// hintWiderSearch says how a query that found nothing was narrowed. An empty
// listing otherwise reads as "that session does not exist", when it is often
// under another agent or directory.
func hintWiderSearch(w io.Writer, cmd Command, cwd string) {
	query := cmd.Target.Query
	if query == "" {
		return
	}
	if cmd.Target.Provider != "" || cwd != "" {
		scope := strings.TrimSpace(cmd.Target.Provider + " sessions")
		if cwd != "" {
			scope += " in " + cwd
		}
		fmt.Fprintf(w, "catchup: searched only %s; to search everything: catchup --all-dirs -q %q\n", scope, query)
	}
	if len(strings.Fields(query)) > 1 {
		fmt.Fprintln(w, "catchup: -q matches the words together, as one phrase; try a single word")
	}
}

// expandTilde resolves a leading ~ against this process's home. The shell
// normally does this, but --dir=~/x (the inline = form) and values quoted in
// scripts arrive with the tilde intact.
func expandTilde(dir string) string {
	rest, ok := strings.CutPrefix(dir, "~")
	// filepath.Separator accepts ~\proj alongside ~/proj on Windows, where
	// cmd.exe expands neither. Anything else after the tilde (~user/x) names
	// another account's home, which is not ours to resolve.
	if !ok || (rest != "" && rest[0] != '/' && rest[0] != filepath.Separator) {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return dir
	}
	return filepath.Join(home, rest)
}

// orList renders names the way an error message reads them: "a, b, or c".
func orList(names []string) string {
	if len(names) < 2 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + ", or " + names[len(names)-1]
}

// selectProvider maps a provider name to its implementation. The set is closed
// and small, so this is a switch, not a registry.
func selectProvider(name string) (session.Provider, error) {
	switch name {
	case session.ProviderAmp:
		return amp.New(), nil
	case session.ProviderCodex:
		return codex.New(), nil
	case session.ProviderClaude:
		return claude.New(), nil
	case session.ProviderAgy:
		return agy.New(), nil
	case session.ProviderCline:
		return cline.New(), nil
	case session.ProviderCopilot:
		return copilot.New(), nil
	case session.ProviderCursor:
		return cursor.New(), nil
	case session.ProviderDeepSeek:
		return deepseek.New(), nil
	case session.ProviderGrokBot:
		return grokbot.New(), nil
	case session.ProviderGrok:
		return grok.New(), nil
	case session.ProviderOpenCode:
		return opencode.New(), nil
	case session.ProviderPiAgent:
		return piagent.New(), nil
	case session.ProviderZCode:
		return zcode.New(), nil
	default:
		if name == "list" {
			return nil, fmt.Errorf(`unknown agent "list"; did you mean catchup --list?`)
		}
		if name == "version" {
			return nil, fmt.Errorf(`unknown agent "version"; did you mean catchup --version?`)
		}
		if name == "antigravity" {
			return nil, fmt.Errorf(`unknown agent "antigravity"; Antigravity's agent name is agy`)
		}
		if name == "cc" {
			return nil, fmt.Errorf(`unknown agent "cc"; Claude Code's agent name is claude`)
		}
		if name == "dsh" {
			return nil, fmt.Errorf(`unknown agent "dsh"; DeepSeek Harness's agent name is deepseek`)
		}
		return nil, fmt.Errorf("unknown agent %q (want %s); run catchup --help", name, orList(session.Providers))
	}
}

// stampProvider fills a Source's provider name when the provider's Resolve
// left it empty, so downstream dispatch (forkCommand, seed prompts) always
// knows which agent the session belongs to.
func stampProvider(src session.Source, name string) session.Source {
	if src.Ref.Provider == "" {
		src.Ref.Provider = name
	}
	return src
}

// newestAcross finds the single newest session in cwd across every provider.
// It is what lets both a bare read and a bare fork omit the agent name.
func newestAcross(ctx context.Context, roots session.Roots, cwd string) (session.Source, error) {
	var latest session.Source
	var have bool
	var failures []error
	for _, name := range session.Providers {
		prov, err := selectProvider(name)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		src, err := newestInCwd(ctx, prov, roots, name, cwd)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !have || src.UpdatedAt.After(latest.UpdatedAt) {
			latest, have = src, true
		}
	}
	if have {
		return latest, nil
	}
	if len(failures) > 0 {
		// Every provider struck out; each failure line already carries its
		// own hint (where that agent's sessions actually are, or that it has
		// none), so the aggregate reads as a diagnosis, not a dead end.
		var b strings.Builder
		if cwd == "" {
			b.WriteString("no sessions found")
		} else {
			fmt.Fprintf(&b, "no sessions found in %s", cwd)
		}
		for _, f := range failures {
			b.WriteString("\n  ")
			b.WriteString(f.Error())
		}
		return session.Source{}, errors.New(b.String())
	}
	return session.Source{}, fmt.Errorf("no agents available")
}

// installSkill writes skillMD's stub to "<dir>/catchup/SKILL.md" for one provider, or
// for every provider in session.Providers when provider is "". Providers with no
// entry in skillDirs are skipped rather than erroring, so the closed provider
// set and the skill-directory set can evolve independently.
func installSkill(provider string, skillDirs map[string]string, skillMD []byte, stdout io.Writer) error {
	stub, err := skillStub(skillMD)
	if err != nil {
		return err
	}
	names := session.Providers
	if provider != "" {
		if _, err := selectProvider(provider); err != nil {
			return err
		}
		if _, ok := skillDirs[provider]; !ok {
			return fmt.Errorf("install-skill %s: no known local skill directory", provider)
		}
		names = []string{provider}
	}

	installed := make(map[string]bool)
	for _, name := range names {
		dir, ok := skillDirs[name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, "catchup", "SKILL.md")
		if installed[path] {
			continue
		}
		installed[path] = true
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return fmt.Errorf("install-skill %s: %w", name, err)
		}
		if err := os.WriteFile(path, stub, 0o644); err != nil {
			return fmt.Errorf("install-skill %s: %w", name, err)
		}
		fmt.Fprintf(stdout, "installed %s\n", path)
	}
	if len(installed) > 0 {
		fmt.Fprintln(stdout, "Tip: enable quota visibility before your next handoff (Claude Code / Codex CLI).")
		fmt.Fprintln(stdout, "Setup: https://github.com/wilbeibi/catchup/blob/main/recipes/quota-visibility.md")
	}
	return nil
}

// newestInCwd resolves a provider's newest session in cwd. When there is
// none, the error says where that provider's sessions actually are, so a
// first run in the wrong directory ends with a next step instead of a dead
// end.
func newestInCwd(ctx context.Context, prov session.Provider, roots session.Roots, name, cwd string) (session.Source, error) {
	sums, err := prov.List(ctx, roots, session.ListOptions{Cwd: cwd, RealCwd: session.ResolveLinks(cwd), Limit: 1})
	if err != nil {
		return session.Source{}, err
	}
	if len(sums) == 0 {
		if cwd == "" {
			return session.Source{}, fmt.Errorf("%s: no sessions anywhere", name)
		}
		return session.Source{}, fmt.Errorf("%s: no sessions in %s; %s", name, cwd, absenceHint(ctx, prov, roots))
	}
	src, err := prov.Resolve(ctx, roots, sums[0].Ref.SessionID)
	if err != nil {
		return session.Source{}, err
	}
	if src.Ref.Provider == "" {
		src.Ref.Provider = name
	}
	return src, nil
}

// absenceHint reports where a provider's sessions are when the current
// directory has none: the newest session's directory and age, or the fact
// that the provider has no readable history at all.
func absenceHint(ctx context.Context, prov session.Provider, roots session.Roots) string {
	sums, err := prov.List(ctx, roots, session.ListOptions{Limit: 1})
	if err != nil || len(sums) == 0 {
		return "no sessions anywhere"
	}
	s := sums[0]
	where := s.Cwd
	if where == "" {
		where = "an unknown directory"
	}
	if s.UpdatedAt.IsZero() {
		return fmt.Sprintf("newest is in %s", where)
	}
	return fmt.Sprintf("newest is in %s (%s)", where, s.UpdatedAt.Local().Format("2006-01-02 15:04"))
}

// resolveRank returns the rank-th Source (1-based) of the listing the provider
// would produce for opts. Ranks resolve the same way for every provider — the
// row order List returns — so the composition lives here once instead of
// once per provider.
func resolveRank(ctx context.Context, prov session.Provider, name string, roots session.Roots, opts session.ListOptions, rank int) (session.Source, error) {
	if rank < 1 {
		return session.Source{}, fmt.Errorf("%s: rank must be >= 1", name)
	}
	opts.Limit = rank
	sums, err := prov.List(ctx, roots, opts)
	if err != nil {
		return session.Source{}, err
	}
	if rank > len(sums) {
		return session.Source{}, fmt.Errorf("%s: rank %d out of range (%d matching sessions)", name, rank, len(sums))
	}
	return prov.Resolve(ctx, roots, sums[rank-1].Ref.SessionID)
}

// locate chooses the right Provider resolution method for the command's
// selection mode. The precedence here mirrors the documented Target semantics:
// explicit id, then rank, then newest. When cwd is set, the newest and rank
// resolutions are scoped to sessions in that directory; --id bypasses the
// directory filter.
//
// In the default case (no explicit selector) an injected current-session id for
// this provider wins over "newest in cwd": only the agent that set it can tell
// its live session from another of its sessions sharing the directory, which
// recency cannot. Providers with no such signal fall through to newest-in-cwd.
func locate(ctx context.Context, prov session.Provider, roots session.Roots, cmd Command, cwd string, current map[string]string) (session.Source, error) {
	switch {
	case cmd.Target.SessionID != "":
		return prov.Resolve(ctx, roots, cmd.Target.SessionID)
	case cmd.Target.Rank > 0:
		opts := session.ListOptions{Query: cmd.Target.Query, Cwd: cwd, RealCwd: session.ResolveLinks(cwd), Show: cmd.Show}
		return resolveRank(ctx, prov, cmd.Target.Provider, roots, opts, cmd.Target.Rank)
	case current[cmd.Target.Provider] != "":
		// An unsaved session (codex exec --ephemeral) has an id but no log.
		if src, err := prov.Resolve(ctx, roots, current[cmd.Target.Provider]); err == nil {
			return src, nil
		}
	}
	return newestInCwd(ctx, prov, roots, cmd.Target.Provider, cwd)
}

// visible hides the optional entries --show did not ask for; every read goes
// through it before any trim, so the trims count only what will be shown. A
// session that holds none of them, because it made no calls or because its
// agent's calls are not read, gets a warning rather than a silent no-op.
func visible(t session.Thread, show []string, stderr io.Writer) session.Thread {
	shown := t.Visible(show)
	if len(show) > 0 && len(shown.Entries) == len(t.Visible(nil).Entries) {
		fmt.Fprintln(stderr, "catchup: --show tools: no tool calls read from this session")
	}
	return shown
}

// aroundContext is how many turns on each side of a matched turn a keyword read
// keeps. It is fixed rather than a flag: one turn is what makes a matched answer
// readable — it carries the question that prompted it — and a reader who wants
// more has the whole session one command away. A tunable here would be a second
// way to spell "how much", next to --last and --since-compact.
const aroundContext = 1

// turnsAround trims a thread to the turns holding the query, each widened by
// context turns on either side, with overlapping windows merged. hits are entry
// indexes from ListOptions.MatchedEntries.
//
// Turns, not lines, are the unit because turns are the part a pipe cannot
// reconstruct: `catchup claude | rg -C3 memex` already answers "a few lines
// around the hit", and it answers it better than a flag would, but rg cannot
// know that an exchange begins at a user message, so its window drops the
// question that produced a matched answer and keeps three lines of whatever
// preceded it. This keeps what only the reader of the transcript knows.
//
// It sets Thread.Excerpt so the rendered head says the result is a slice: the
// timeline renumbers from 1, and a reader handed six entries has no other way
// to tell them from a six-entry session.
func turnsAround(t session.Thread, hits []int, context int, query string) session.Thread {
	starts := turnStarts(t.Entries)
	if len(starts) == 0 || len(hits) == 0 {
		return t
	}

	// Widen each hit's turn, merging into the previous window when the two
	// touch. Adjacent windows merge too: a gap of zero turns is not a gap, and
	// splitting one would claim an elision that never happened.
	type span struct{ from, to int } // turn indexes, inclusive
	var spans []span
	for _, h := range hits {
		c := turnOf(starts, h)
		w := span{max(c-context, 0), min(c+context, len(starts)-1)}
		if n := len(spans); n > 0 && w.from <= spans[n-1].to+1 {
			spans[n-1].to = max(spans[n-1].to, w.to)
			continue
		}
		spans = append(spans, w)
	}

	total := len(t.Entries)
	var kept []session.Entry
	var ranges []string
	for _, w := range spans {
		from := starts[w.from]
		to := total
		if w.to+1 < len(starts) {
			to = starts[w.to+1]
		}
		kept = append(kept, t.Entries[from:to]...)
		ranges = append(ranges, entryRange(from+1, to))
	}
	t.Entries = kept
	t.Query = query
	t.Excerpt = fmt.Sprintf("%q matched %s; source %s %s of %d", query, plural(len(hits), "entry", "entries"),
		nounFor(len(kept), "entry", "entries"), strings.Join(ranges, ", "), total)
	return t
}

// turnStarts returns the entry index each turn begins at. A turn begins at a
// user message, exactly as lastTurns counts them; whatever precedes the first
// one is its own leading turn rather than being dropped, because a session can
// open with an assistant entry (a resumed thread, a compaction marker).
func turnStarts(entries []session.Entry) []int {
	var starts []int
	for i, e := range entries {
		if i == 0 || e.StartsTurn() {
			starts = append(starts, i)
		}
	}
	return starts
}

// turnOf returns the index in starts of the turn containing entry i.
func turnOf(starts []int, i int) int {
	for n := len(starts) - 1; n > 0; n-- {
		if starts[n] <= i {
			return n
		}
	}
	return 0
}

// entryRange names a half-open entry span in the source's 1-based numbering,
// as "4" for one entry and "4-9" for several.
func entryRange(first, past int) string {
	if past-first == 0 {
		return strconv.Itoa(first)
	}
	return strconv.Itoa(first) + "-" + strconv.Itoa(past)
}

// plural counts in words, as "1 entry" or "3 entries", and nounFor is its noun
// alone, for a phrase that carries the count elsewhere. They exist so Excerpt
// reads as a sentence.
func plural(n int, one, many string) string {
	return strconv.Itoa(n) + " " + nounFor(n, one, many)
}

func nounFor(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// lastTurns trims a thread to its final n exchanges, preserving the Source. A
// turn begins at each user message sent between turns, so this keeps everything
// from the n-th-from-last of those onward — the user's prompt plus every
// assistant reply (and any compaction markers) that follow it. With fewer than n
// user turns, the whole thread is kept. It lives here, not in render, so the
// renderer stays a pure function of the Thread it is given.
func lastTurns(t session.Thread, n int) session.Thread {
	count := 0
	for i := len(t.Entries) - 1; i >= 0; i-- {
		e := t.Entries[i]
		if e.StartsTurn() {
			if count++; count == n {
				t.Entries = t.Entries[i:]
				return t
			}
		}
	}
	return t
}

// withOpening puts back the first user message of full when the trim to tail
// cut it off, and reports whether it did. A reseeded agent reads the last
// turns against the goal the session opened with; the read path keeps the
// plain tail, which is what --last promises a reader.
func withOpening(full, tail session.Thread) (session.Thread, bool) {
	for _, e := range full.Entries[:len(full.Entries)-len(tail.Entries)] {
		if e.StartsTurn() {
			tail.Entries = append([]session.Entry{e}, tail.Entries...)
			return tail, true
		}
	}
	return tail, false
}

// sinceCompact trims a thread to what the agent itself resumed with: the last
// KindCompact entry, everything after it, and the earlier entries the log
// marks Retained — the turns the model still held once the compaction had
// replaced the rest. Agents disagree about what a compaction keeps (Claude
// puts a summary on the marker and keeps nothing else; Codex keeps every user
// turn verbatim and hides only its own side; Pi keeps a tail of turns below
// the summary), so the shape of the cut belongs to each provider, which
// records it as the marker's position and its Retained marks. Here there is
// one rule over both.
//
// A thread with no compaction marker is returned unchanged, which is what lets
// a caller (e.g. a skill) apply this unconditionally.
func sinceCompact(t session.Thread) session.Thread {
	for i := len(t.Entries) - 1; i >= 0; i-- {
		if t.Entries[i].Kind != session.KindCompact {
			continue
		}
		kept := make([]session.Entry, 0, len(t.Entries)-i)
		for _, e := range t.Entries[:i] {
			if e.Retained {
				kept = append(kept, e)
			}
		}
		if strings.TrimSpace(t.Entries[i].Text) == "" {
			t.Warnings = append(t.Warnings,
				"this agent's log marks the compaction but keeps no readable summary; use --last N if you also need earlier turns")
		}
		t.Entries = append(kept, t.Entries[i:]...)
		return t
	}
	return t
}
