package cli

import (
	"bytes"
	_ "embed"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Claude Code gets its recall guidance as a skill, not a section of
// CLAUDE.md: a skill costs its description in every session and the rest
// only when it is used. Install writes it as a user skill, one file in
// Claude Code's skills directory:
//
//	<config dir>/skills/shmem/SKILL.md
//
// The file's frontmatter carries a metadata block naming shmem install
// as its writer, which is how a later install knows the file is its own
// to rewrite:
//
//	metadata:
//	  installed-by: shmem install
//	  version: "1"
//
// Bump that version in skill/SKILL.md whenever its text changes.

//go:embed skill/SKILL.md
var claudeSkillDoc string

// claudeSkillInstalledBy is the installed-by value that marks a skill
// as one shmem install wrote.
const claudeSkillInstalledBy = "shmem install"

// claudeSkillDir is the skill's directory under Claude Code's config
// directory.
func claudeSkillDir(configDir string) string {
	return filepath.Join(configDir, "skills", "shmem")
}

// skillMarker reads the installed-by and version entries of the
// metadata block in a SKILL.md's frontmatter, "" for one that isn't
// there. It reads lines, not YAML: skill frontmatter is read leniently
// by the agents that load it, and a description a YAML parser rejects
// must not hide the marker. Nothing else in the frontmatter matters.
func skillMarker(doc string) (installedBy, version string) {
	lines := strings.Split(strings.ReplaceAll(doc, "\r\n", "\n"), "\n")
	if len(lines) == 0 || strings.TrimRight(lines[0], " \t") != "---" {
		return "", ""
	}
	inBlock := false
	for _, line := range lines[1:] {
		if strings.TrimRight(line, " \t") == "---" {
			break
		}
		indented := strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")
		if !indented {
			inBlock = strings.TrimRight(line, " \t") == "metadata:"
			continue
		}
		if !inBlock {
			continue
		}
		key, value, ok := strings.Cut(strings.TrimSpace(line), ":")
		if !ok {
			continue
		}
		value = strings.Trim(strings.TrimSpace(value), `"'`)
		switch strings.TrimSpace(key) {
		case "installed-by":
			installedBy = value
		case "version":
			version = value
		}
	}
	return installedBy, version
}

// claudeSkillForeign reports whether dir is someone else's: it exists
// and is not a directory, its SKILL.md doesn't carry shmem's marker, or
// it is a plugin (a .claude-plugin directory). A directory that is
// missing, or holds neither, is free to use.
func claudeSkillForeign(dir string) bool {
	fi, err := os.Stat(dir)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if !fi.IsDir() {
		return true
	}
	data, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	if err == nil {
		installedBy, _ := skillMarker(string(data))
		return installedBy != claudeSkillInstalledBy
	}
	if !os.IsNotExist(err) {
		return true
	}
	_, err = os.Lstat(filepath.Join(dir, ".claude-plugin"))
	return !os.IsNotExist(err)
}

// installClaudeSkill writes the skill under Claude Code's config
// directory, rewriting the file only when its content differs. It
// reports false, having written nothing, when skills/shmem is someone
// else's.
func installClaudeSkill(configDir string) (bool, error) {
	dir := claudeSkillDir(configDir)
	if claudeSkillForeign(dir) {
		return false, nil
	}
	path := filepath.Join(dir, "SKILL.md")
	if err := writeFileIfChanged(path, []byte(claudeSkillDoc)); err != nil {
		return false, fmt.Errorf("write %s: %w", path, err)
	}
	return true, nil
}

// writeFileIfChanged writes data to path through a temp file and a
// rename, so an agent reading the file never sees half of it, and
// leaves a file that already holds data alone.
func writeFileIfChanged(path string, data []byte) error {
	if existing, err := os.ReadFile(path); err == nil && bytes.Equal(existing, data) {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// removeAgentDocSnippet takes shmem's "## Memory (shmem)" section out
// of an agent's doc, with the bounds appendAgentDocSnippet replaces it
// by: the heading through the line before the next "## " heading, or
// the end of the file. Everything else stays as it was, except that a
// section at the end takes with it the blank line install put before
// it. A file left with nothing but whitespace is left empty, not
// deleted. A missing file, or one with no section, is not touched.
func removeAgentDocSnippet(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	const heading = "## Memory (shmem)"
	doc := string(data)
	if !strings.Contains(doc, heading) {
		return nil
	}
	for {
		start := strings.Index(doc, heading)
		if start < 0 {
			break
		}
		rest := doc[start+len(heading):]
		if end := strings.Index(rest, "\n## "); end >= 0 {
			doc = doc[:start] + rest[end+1:]
			continue
		}
		doc = doc[:start]
		if strings.HasSuffix(doc, "\n\n") {
			doc = doc[:len(doc)-1]
		}
	}
	if strings.TrimSpace(doc) == "" {
		doc = ""
	}
	// Written in place, as appendAgentDocSnippet does, so a CLAUDE.md
	// linked from a dotfiles checkout stays a link.
	return os.WriteFile(path, []byte(doc), 0o644)
}
