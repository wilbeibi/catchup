package session

import (
	"path/filepath"
	"runtime"
	"testing"
)

// installableProviders have known local skill directories. Grok Bot uses
// cloud skills and must not acquire a fabricated local installation path.
var installableProviders = []string{
	ProviderCodex, ProviderClaude, ProviderAgy, ProviderOpenCode,
	ProviderPiAgent, ProviderCline, ProviderCursor,
	ProviderZCode, ProviderDeepSeek, ProviderCopilot, ProviderAmp, ProviderGrok,
}

// noEnv is the environment of a machine that overrides nothing.
func noEnv(string) string { return "" }

// envFrom serves a fixed map, so a case can override one variable without
// disturbing the rest.
func envFrom(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// Expected paths are built with filepath.Join against a real temp home rather
// than written as literals, so the assertions state "this subpath under home"
// on every platform instead of baking in a separator.
func TestResolveRootsDefaults(t *testing.T) {
	home := t.TempDir()
	got := ResolveRoots(noEnv, home)
	data := filepath.Join(home, ".config")
	if runtime.GOOS == "darwin" {
		data = filepath.Join(home, "Library", "Application Support")
	}
	if runtime.GOOS == "windows" {
		data = filepath.Join(home, "AppData", "Roaming")
	}
	want := Roots{
		CursorDesktop: filepath.Join(data, "Cursor"),
		GrokBot:       filepath.Join(data, "Grok Bot"),
		Amp:           filepath.Join(home, ".local", "share", "amp"),
		Codex:         filepath.Join(home, ".codex"),
		Claude:        filepath.Join(home, ".claude"),
		Agy:           filepath.Join(home, ".gemini", "antigravity-cli"),
		OpenCode:      filepath.Join(home, ".local", "share", "opencode"),
		PiAgent:       filepath.Join(home, ".pi", "agent"),
		Cline:         filepath.Join(home, ".cline"),
		Cursor:        filepath.Join(home, ".cursor"),
		ZCode:         filepath.Join(home, ".zcode", "cli", "db"),
		DeepSeek:      filepath.Join(home, ".dsh"),
		Copilot:       filepath.Join(home, ".copilot"),
		Grok:          filepath.Join(home, ".grok"),
	}
	if got != want {
		t.Fatalf("roots =\n%+v\nwant\n%+v", got, want)
	}
}

func TestResolveRootsOverrides(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		name string
		env  map[string]string
		get  func(Roots) string
		want string
	}{
		{"CODEX_HOME", map[string]string{"CODEX_HOME": dir}, func(r Roots) string { return r.Codex }, dir},
		{"CLAUDE_CONFIG_DIR", map[string]string{"CLAUDE_CONFIG_DIR": dir}, func(r Roots) string { return r.Claude }, dir},
		{"PI_CODING_AGENT_DIR", map[string]string{"PI_CODING_AGENT_DIR": dir}, func(r Roots) string { return r.PiAgent }, dir},
		{"COPILOT_HOME", map[string]string{"COPILOT_HOME": dir}, func(r Roots) string { return r.Copilot }, dir},
		{"CLINE_DIR", map[string]string{"CLINE_DIR": dir}, func(r Roots) string { return r.Cline }, dir},
		{"ZCODE_HOME", map[string]string{"ZCODE_HOME": dir}, func(r Roots) string { return r.ZCode }, dir},
		{"DSH_HOME", map[string]string{"DSH_HOME": dir}, func(r Roots) string { return r.DeepSeek }, dir},
		{"GROK_HOME", map[string]string{"GROK_HOME": dir}, func(r Roots) string { return r.Grok }, dir},
		// OpenCode hangs off the XDG data dir, not the variable's bare value.
		{"XDG_DATA_HOME", map[string]string{"XDG_DATA_HOME": dir}, func(r Roots) string { return r.OpenCode }, filepath.Join(dir, "opencode")},
		// Cursor prefers its own variable, then XDG, then home.
		{"CURSOR_CONFIG_DIR wins over XDG", map[string]string{"CURSOR_CONFIG_DIR": dir, "XDG_CONFIG_HOME": "/other"}, func(r Roots) string { return r.Cursor }, dir},
		{"XDG_CONFIG_HOME", map[string]string{"XDG_CONFIG_HOME": dir}, func(r Roots) string { return r.Cursor }, filepath.Join(dir, "cursor")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.get(ResolveRoots(envFrom(tc.env), t.TempDir())); got != tc.want {
				t.Fatalf("root = %q, want %q", got, tc.want)
			}
		})
	}
}

// Roots documents that every field is an absolute path. A relative root would
// be resolved against the process's working directory, so a provider would
// look for history somewhere inside the user's project.
func TestResolveRootsAreAbsolute(t *testing.T) {
	r := ResolveRoots(noEnv, t.TempDir())
	for name, path := range map[string]string{
		"Codex": r.Codex, "Claude": r.Claude, "Agy": r.Agy, "OpenCode": r.OpenCode,
		"PiAgent": r.PiAgent, "Cline": r.Cline, "Cursor": r.Cursor, "CursorDesktop": r.CursorDesktop, "GrokBot": r.GrokBot,
		"ZCode": r.ZCode, "DeepSeek": r.DeepSeek, "Grok": r.Grok,
	} {
		if path == "" {
			t.Errorf("%s root is empty", name)
		} else if !filepath.IsAbs(path) {
			t.Errorf("%s root = %q, want an absolute path", name, path)
		}
	}
}

// Skill directories carry the same absolute-path requirement as roots, and for
// a sharper reason: install-skill writes SKILL.md there, so a relative entry
// would stamp the file into whatever directory catchup was run from instead of
// the agent's global skills dir.
func TestResolveSkillDirsCoverInstallableProviders(t *testing.T) {
	home := t.TempDir()
	dirs := ResolveSkillDirs(ResolveRoots(noEnv, home), home)
	for _, p := range installableProviders {
		dir, ok := dirs[p]
		if !ok {
			t.Errorf("no skill dir for provider %q", p)
			continue
		}
		if !filepath.IsAbs(dir) {
			t.Errorf("skill dir for %q = %q, want an absolute path", p, dir)
		}
	}
	if len(dirs) != len(installableProviders) {
		t.Errorf("skill dirs = %d entries, want %d: %+v", len(dirs), len(installableProviders), dirs)
	}
}

// The skill dirs that follow a provider's history root must track an override
// of that root; the ones pinned to a fixed convention must not.
func TestResolveSkillDirsFollowOverrides(t *testing.T) {
	home, claude, dsh, grok, data := t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir(), t.TempDir()
	env := map[string]string{
		"CLAUDE_CONFIG_DIR": claude,
		"DSH_HOME":          dsh,
		"GROK_HOME":         grok,
		"XDG_DATA_HOME":     data,
	}
	dirs := ResolveSkillDirs(ResolveRoots(envFrom(env), home), home)
	for p, want := range map[string]string{
		ProviderClaude:   filepath.Join(claude, "skills"),
		ProviderDeepSeek: filepath.Join(dsh, "skills"),
		ProviderGrok:     filepath.Join(grok, "skills"),
		// OpenCode discovers skills under ~/.config, not $XDG_DATA_HOME, so
		// its history override must leave the skill dir alone — and the dir
		// must still be rooted at home.
		ProviderOpenCode: filepath.Join(home, ".config", "opencode", "skills"),
		// Codex's dir is fixed; ZCode and default PiAgent share that entry so
		// pi does not see a duplicate copy under ~/.pi/agent/skills.
		ProviderCodex:   filepath.Join(home, ".agents", "skills"),
		ProviderZCode:   filepath.Join(home, ".agents", "skills"),
		ProviderPiAgent: filepath.Join(home, ".agents", "skills"),
	} {
		if got := dirs[p]; got != want {
			t.Errorf("skill dir for %q = %q, want %q", p, got, want)
		}
	}

	piDir := t.TempDir()
	piOverride := ResolveSkillDirs(ResolveRoots(envFrom(map[string]string{"PI_CODING_AGENT_DIR": piDir}), home), home)
	if got, want := piOverride[ProviderPiAgent], filepath.Join(piDir, "skills"); got != want {
		t.Errorf("skill dir for %q with PI_CODING_AGENT_DIR = %q, want %q", ProviderPiAgent, got, want)
	}
}

func TestResolveCurrent(t *testing.T) {
	if got := ResolveCurrent(noEnv); len(got) != 0 {
		t.Fatalf("current = %+v, want empty", got)
	}
	got := ResolveCurrent(envFrom(map[string]string{"CLAUDE_CODE_SESSION_ID": "sess-1"}))
	if len(got) != 1 || got[ProviderClaude] != "sess-1" {
		t.Fatalf("current = %+v", got)
	}
	got = ResolveCurrent(envFrom(map[string]string{"COPILOT_AGENT_SESSION_ID": "sess-2"}))
	if len(got) != 1 || got[ProviderCopilot] != "sess-2" {
		t.Fatalf("current = %+v", got)
	}
	got = ResolveCurrent(envFrom(map[string]string{"ANTIGRAVITY_CONVERSATION_ID": "sess-3"}))
	if len(got) != 1 || got[ProviderAgy] != "sess-3" {
		t.Fatalf("current = %+v", got)
	}
	got = ResolveCurrent(envFrom(map[string]string{"CURSOR_CONVERSATION_ID": "sess-4"}))
	if len(got) != 1 || got[ProviderCursor] != "sess-4" {
		t.Fatalf("current = %+v", got)
	}
	// Codex started from a Pi shell: each names its own session.
	got = ResolveCurrent(envFrom(map[string]string{"CODEX_THREAD_ID": "sess-6", "PI_SESSION_ID": "sess-7"}))
	if len(got) != 2 || got[ProviderCodex] != "sess-6" || got[ProviderPiAgent] != "sess-7" {
		t.Fatalf("current = %+v", got)
	}
	got = ResolveCurrent(envFrom(map[string]string{"OPENCODE_SESSION_ID": "sess-8", "DSH_SESSION_ID": "sess-9"}))
	if len(got) != 2 || got[ProviderOpenCode] != "sess-8" || got[ProviderDeepSeek] != "sess-9" {
		t.Fatalf("current = %+v", got)
	}
	got = ResolveCurrent(envFrom(map[string]string{"GROK_SESSION_ID": "sess-5", "CURSOR_CONVERSATION_ID": "sess-5"}))
	if len(got) != 1 || got[ProviderGrok] != "sess-5" {
		t.Fatalf("unified agent-host env must claim grok without shadowing cursor: %+v", got)
	}
}
