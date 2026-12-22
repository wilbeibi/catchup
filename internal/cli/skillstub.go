package cli

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/wilbeibi/catchup/internal/session"
)

// An upgrade replaces the binary but none of the files install-skill wrote, so
// an installed manual goes stale. The installed SKILL.md therefore carries only
// the trigger, and --skill prints the manual this binary was built with.
const stubBody = `
# catchup

Before any other catchup command, run ` + "`catchup --skill`" + ` and follow the manual it prints. It matches the installed binary, so do not guess commands or flags without it.

If catchup rejects ` + "`--skill`" + ` as an unknown flag, the binary is older than this file. Use ` + "`catchup --help`" + ` instead.
`

const fmDelim = "---\n"

// splitFrontmatter splits md into the frontmatter body and the remainder
// starting at the closing "---" line. ok is false when md does not open with
// a frontmatter block.
func splitFrontmatter(md []byte) (body, rest []byte, ok bool) {
	if !bytes.HasPrefix(md, []byte(fmDelim)) {
		return nil, nil, false
	}
	after := md[len(fmDelim):]
	// The closing delimiter is a whole "---" line: matching a bare "\n---"
	// would also hit a body line that merely starts with dashes.
	end := bytes.Index(after, []byte("\n---\n"))
	if end < 0 && bytes.HasSuffix(after, []byte("\n---")) {
		end = len(after) - len("\n---")
	}
	if end < 0 {
		return nil, nil, false
	}
	return after[:end+1], after[end+1:], true
}

// skillStub keeps skillMD's frontmatter, which decides when an agent loads the
// skill, and replaces the manual below it with stubBody.
func skillStub(skillMD []byte) ([]byte, error) {
	fm, _, ok := splitFrontmatter(bytes.ReplaceAll(skillMD, []byte("\r\n"), []byte("\n")))
	if !ok {
		return nil, fmt.Errorf("embedded SKILL.md has no frontmatter")
	}
	return []byte(fmDelim + string(fm) + fmDelim + stubBody), nil
}

// warnFullSkill names the first installed copy that still holds a whole manual,
// as install-skill wrote them through v1.6.0. Nothing else tells those users to
// reinstall. Delete it once those copies are rare.
func warnFullSkill(skillDirs map[string]string, stderr io.Writer) {
	for _, name := range session.Providers {
		dir, ok := skillDirs[name]
		if !ok {
			continue
		}
		path := filepath.Join(dir, "catchup", "SKILL.md")
		md, err := os.ReadFile(path)
		if err != nil || bytes.Contains(md, []byte("catchup --skill")) {
			continue // absence is a choice, and a stub cannot go stale
		}
		fmt.Fprintf(stderr, "%s holds a full manual, which goes stale on upgrade; run: catchup install-skill\n", path)
		return
	}
}
