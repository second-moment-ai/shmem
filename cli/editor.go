package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/second-moment-ai/shmem/internal/projects"
)

// Editor plumbing for the commit-style share flow. Mirrors git:
// SHMEM_EDITOR > VISUAL > EDITOR > vi. The buffer holds the fact
// content above a git-style scissors line ("--- >8 ---"); everything
// below the scissors is informational and stripped on save. A scissors
// line — not '#'-comment stripping — because fact content is markdown
// and legitimately contains '#' headings. Saving shares; emptying the
// content aborts.

const scissors = "# ────────────────────── >8 ──────────────────────"

// resolveEditor returns the editor command line to use.
func resolveEditor() string {
	for _, v := range []string{"SHMEM_EDITOR", "VISUAL", "EDITOR"} {
		if e := os.Getenv(v); e != "" {
			return e
		}
	}
	return "vi"
}

// openInEditor opens path in the resolved editor, attached to the tty.
func openInEditor(path string) error {
	parts := strings.Fields(resolveEditor())
	parts = append(parts, path)
	c := exec.Command(parts[0], parts[1:]...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return c.Run()
}

// editFactContent opens content in a SHARE_EDITMSG-style buffer with an
// informational trailer and returns what the user saved. aborted=true
// means the user emptied the buffer (nothing shared).
func editFactContent(content string, trailerLines []string) (edited string, aborted bool, err error) {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(content))
	b.WriteString("\n\n")
	b.WriteString(scissors)
	b.WriteString("\n# Everything below the scissors is ignored.\n")
	for _, line := range trailerLines {
		b.WriteString("# " + line + "\n")
	}
	b.WriteString("# Save and close to share. Empty the content to abort.\n")

	dir := projects.GetShmemRoot()
	if err := os.MkdirAll(dir, 0700); err != nil {
		return "", false, err
	}
	path := filepath.Join(dir, "SHARE_EDITMSG")
	if err := os.WriteFile(path, []byte(b.String()), 0600); err != nil {
		return "", false, err
	}
	defer os.Remove(path)

	if err := openInEditor(path); err != nil {
		return "", false, fmt.Errorf("editor: %w", err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return "", false, err
	}
	return parseScissorsBuffer(string(data))
}

// parseScissorsBuffer strips the scissors trailer and returns the
// content. aborted=true when nothing remains.
func parseScissorsBuffer(s string) (string, bool, error) {
	if i := strings.Index(s, scissors); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return "", true, nil
	}
	return s, false, nil
}
