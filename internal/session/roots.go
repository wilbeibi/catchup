package session

import (
	"path/filepath"
	"runtime"
)

// ResolveRoots determines each provider's history location from the
// environment, falling back to the conventional default under home when the
// override variable is unset.
//
//	Codex    : $CODEX_HOME          else <home>/.codex
//	Claude   : $CLAUDE_CONFIG_DIR   else <home>/.claude
//	Agy      : <home>/.gemini/antigravity-cli (Antigravity documents no override)
//	OpenCode : $XDG_DATA_HOME/opencode else <home>/.local/share/opencode
//	PiAgent  : $PI_CODING_AGENT_DIR else <home>/.pi/agent
//	Cline    : $CLINE_DIR           else <home>/.cline
//	Cursor   : $CURSOR_CONFIG_DIR   else $XDG_CONFIG_HOME/cursor else <home>/.cursor
//	ZCode    : $ZCODE_HOME          else <home>/.zcode/cli/db (the dir holding db.sqlite)
//	DeepSeek : $DSH_HOME            else <home>/.dsh
//	Copilot  : $COPILOT_HOME        else <home>/.copilot
//	Grok     : $GROK_HOME           else <home>/.grok
//
// getenv and home are passed in rather than read from the os package so that
// root resolution is a pure function and can be tested without touching the
// real environment. main wires in os.Getenv and os.UserHomeDir.
func ResolveRoots(getenv func(string) string, home string) Roots {
	codex := getenv("CODEX_HOME")
	if codex == "" {
		codex = filepath.Join(home, ".codex")
	}

	claude := getenv("CLAUDE_CONFIG_DIR")
	if claude == "" {
		claude = filepath.Join(home, ".claude")
	}

	agy := filepath.Join(home, ".gemini", "antigravity-cli")

	opencode := getenv("XDG_DATA_HOME")
	if opencode != "" {
		opencode = filepath.Join(opencode, "opencode")
	} else {
		opencode = filepath.Join(home, ".local", "share", "opencode")
	}

	piAgent := getenv("PI_CODING_AGENT_DIR")
	if piAgent == "" {
		piAgent = filepath.Join(home, ".pi", "agent")
	}

	cline := getenv("CLINE_DIR")
	if cline == "" {
		cline = filepath.Join(home, ".cline")
	}

	cursor := getenv("CURSOR_CONFIG_DIR")
	if cursor == "" {
		if xdg := getenv("XDG_CONFIG_HOME"); xdg != "" {
			cursor = filepath.Join(xdg, "cursor")
		} else {
			cursor = filepath.Join(home, ".cursor")
		}
	}

	// The dir holding db.sqlite, not the file, so tests can point at a temp dir.
	zcode := getenv("ZCODE_HOME")
	if zcode == "" {
		zcode = filepath.Join(home, ".zcode", "cli", "db")
	}

	deepseek := getenv("DSH_HOME")
	if deepseek == "" {
		deepseek = filepath.Join(home, ".dsh")
	}

	copilot := getenv("COPILOT_HOME")
	if copilot == "" {
		copilot = filepath.Join(home, ".copilot")
	}

	amp := getenv("AMP_DATA_HOME")
	if amp == "" {
		base := getenv("XDG_DATA_HOME")
		if base == "" {
			base = filepath.Join(home, ".local", "share")
		}
		amp = filepath.Join(base, "amp")
	}

	grok := getenv("GROK_HOME")
	if grok == "" {
		grok = filepath.Join(home, ".grok")
	}

	return Roots{GrokBot: filepath.Join(desktopData(getenv, home), "Grok Bot"), CursorDesktop: filepath.Join(desktopData(getenv, home), "Cursor"), Amp: amp, Codex: codex, Claude: claude, Agy: agy, OpenCode: opencode, PiAgent: piAgent, Cline: cline, Cursor: cursor, ZCode: zcode, DeepSeek: deepseek, Copilot: copilot, Grok: grok}
}

// desktopData follows Electron's per-platform appData directory.
func desktopData(getenv func(string) string, home string) string {
	switch runtime.GOOS {
	case "darwin":
		return filepath.Join(home, "Library", "Application Support")
	case "windows":
		if dir := getenv("APPDATA"); dir != "" {
			return dir
		}
		return filepath.Join(home, "AppData", "Roaming")
	default:
		if dir := getenv("XDG_CONFIG_HOME"); dir != "" {
			return dir
		}
		return filepath.Join(home, ".config")
	}
}

// ResolveSkillDirs returns each provider's global Agent Skills directory,
// keyed by provider name — the base path under which "catchup/SKILL.md" is
// installed. These follow each agent's own skill-discovery convention, which
// is not always the provider's history root:
//
//	Codex    : <home>/.agents/skills          (fixed; ignores $CODEX_HOME)
//	Claude   : roots.Claude/skills             (respects $CLAUDE_CONFIG_DIR)
//	Agy      : <home>/.gemini/config/skills    (the one dir all three
//	           Antigravity flavors — AGY, CLI, IDE — discover; paths like
//	           ~/.gemini/skills or ~/.gemini/antigravity-cli/skills are
//	           flavor-specific)
//	OpenCode : <home>/.config/opencode/skills  (fixed; not $XDG_DATA_HOME)
//	PiAgent  : <home>/.agents/skills           (shares Codex's entry by default;
//	           pi discovers ~/.agents/skills and flags a skipped duplicate when
//	           ~/.pi/agent/skills also has a copy; uses roots.PiAgent/skills
//	           when $PI_CODING_AGENT_DIR overrides the default root)
//	Cline    : roots.Cline/skills            (respects $CLINE_DIR; cline also
//	           discovers ~/.agents/skills, but that path is Codex's entry —
//	           one dir per provider keeps installs and drift checks from
//	           stamping the same file twice)
//	Cursor   : roots.Cursor/skills           (respects $CURSOR_CONFIG_DIR)
//	ZCode    : <home>/.agents/skills         (shares Codex's entry: ZCode
//	           discovers ~/.agents/skills, so the same SKILL.md serves both)
//	Copilot  : roots.Copilot/skills          (respects $COPILOT_HOME; Copilot
//	           also discovers ~/.agents/skills — Codex's entry, same reasoning)
//	DeepSeek : roots.DeepSeek/skills         (respects $DSH_HOME; dsh also
//	           discovers ~/.agents/skills — Codex's entry, same reasoning)
//	Grok     : roots.Grok/skills             (respects $GROK_HOME)
func ResolveSkillDirs(roots Roots, home string) map[string]string {
	piSkill := filepath.Join(home, ".agents", "skills")
	if roots.PiAgent != "" && filepath.Clean(roots.PiAgent) != filepath.Join(home, ".pi", "agent") {
		piSkill = filepath.Join(roots.PiAgent, "skills")
	}
	return map[string]string{
		ProviderAmp:      filepath.Join(home, ".config", "amp", "skills"),
		ProviderCodex:    filepath.Join(home, ".agents", "skills"),
		ProviderClaude:   filepath.Join(roots.Claude, "skills"),
		ProviderAgy:      filepath.Join(home, ".gemini", "config", "skills"),
		ProviderOpenCode: filepath.Join(home, ".config", "opencode", "skills"),
		ProviderPiAgent:  piSkill,
		ProviderCline:    filepath.Join(roots.Cline, "skills"),
		ProviderCursor:   filepath.Join(roots.Cursor, "skills"),
		ProviderZCode:    filepath.Join(home, ".agents", "skills"),
		ProviderDeepSeek: filepath.Join(roots.DeepSeek, "skills"),
		ProviderCopilot:  filepath.Join(roots.Copilot, "skills"),
		ProviderGrok:     filepath.Join(roots.Grok, "skills"),
	}
}

// ResolveCurrent reports the session each provider says we are running inside,
// keyed by provider name. The agents below set a variable in every shell they
// spawn, holding the id catchup lists the session under. Codex, OpenCode, Pi and
// DeepSeek Harness were checked on codex 0.180.0, opencode 2.6.7, pi 1.11.0 and
// a dsh session log.
//
// Unified agent-host sets both $GROK_SESSION_ID and $CURSOR_CONVERSATION_ID for
// a Grok session, so $GROK_SESSION_ID claims the shell and leaves Cursor unset.
// An agent started from another agent's shell inherits its variable, so several
// providers can have a current session at once. A provider absent from the map
// (or mapped to "") has none, and the caller falls back to the newest session in
// the working directory.
//
// getenv is injected for the reason given on ResolveRoots.
func ResolveCurrent(getenv func(string) string) map[string]string {
	current := map[string]string{}
	for name, key := range map[string]string{
		ProviderClaude:   "CLAUDE_CODE_SESSION_ID",
		ProviderCopilot:  "COPILOT_AGENT_SESSION_ID",    // the id --resume takes
		ProviderAgy:      "ANTIGRAVITY_CONVERSATION_ID", // the id --conversation takes
		ProviderCodex:    "CODEX_THREAD_ID",
		ProviderOpenCode: "OPENCODE_SESSION_ID",
		ProviderPiAgent:  "PI_SESSION_ID",
		ProviderDeepSeek: "DSH_SESSION_ID",
	} {
		if id := getenv(key); id != "" {
			current[name] = id
		}
	}
	if id := getenv("GROK_SESSION_ID"); id != "" {
		current[ProviderGrok] = id
	} else if id := getenv("CURSOR_CONVERSATION_ID"); id != "" {
		current[ProviderCursor] = id
	}
	return current
}
