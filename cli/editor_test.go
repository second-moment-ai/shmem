package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/projects"
)

func TestResolveEditorPrecedence(t *testing.T) {
	t.Setenv("SHMEM_EDITOR", "")
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")
	if got := resolveEditor(); got != "vi" {
		t.Errorf("default: %q", got)
	}
	t.Setenv("EDITOR", "nano")
	if got := resolveEditor(); got != "nano" {
		t.Errorf("EDITOR: %q", got)
	}
	t.Setenv("VISUAL", "code --wait")
	if got := resolveEditor(); got != "code --wait" {
		t.Errorf("VISUAL beats EDITOR: %q", got)
	}
	t.Setenv("SHMEM_EDITOR", "hx")
	if got := resolveEditor(); got != "hx" {
		t.Errorf("SHMEM_EDITOR wins: %q", got)
	}
}

func TestParseScissorsBuffer(t *testing.T) {
	// Content above the scissors survives verbatim — INCLUDING markdown
	// '#' headings (the reason scissors replaced comment-stripping).
	content, aborted, err := parseScissorsBuffer("# A heading\n\nBody line\n\n" + scissors + "\n# trailer noise\n")
	if err != nil || aborted {
		t.Fatalf("parse: %v %v", err, aborted)
	}
	if !strings.Contains(content, "# A heading") || !strings.Contains(content, "Body line") {
		t.Errorf("content mangled: %q", content)
	}
	if strings.Contains(content, "trailer noise") {
		t.Errorf("trailer leaked into content: %q", content)
	}

	// Emptied content = abort, even with the trailer intact.
	if _, aborted, _ := parseScissorsBuffer("\n\n" + scissors + "\n# trailer\n"); !aborted {
		t.Error("empty content must abort")
	}
	if _, aborted, _ := parseScissorsBuffer("  \n\n"); !aborted {
		t.Error("whitespace buffer must abort")
	}
}

// writeExecutable drops a small script to act as a scripted "editor".
func writeExecutable(t *testing.T, content string) string {
	t.Helper()
	path := t.TempDir() + "/ed.sh"
	if err := os.WriteFile(path, []byte(content), 0700); err != nil {
		t.Fatal(err)
	}
	return path
}

// editFactContent with a scripted "editor" (a command that rewrites the
// buffer) exercises the full round trip without a tty.
func TestEditFactContentRoundTrip(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	_ = projects.GetShmemRoot()

	script := writeExecutable(t, "#!/bin/sh\nprintf '# New heading\\n\\nnew body\\n' > \"$1\"\n")
	t.Setenv("SHMEM_EDITOR", script)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")

	edited, aborted, err := editFactContent("old content", []string{"Target(s): team-memories"})
	if err != nil {
		t.Fatal(err)
	}
	if aborted {
		t.Fatal("must not abort")
	}
	if !strings.Contains(edited, "new body") || !strings.Contains(edited, "# New heading") {
		t.Errorf("edit lost: %q", edited)
	}
}

func TestEditFactContentAbort(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())

	script := writeExecutable(t, "#!/bin/sh\n: > \"$1\"\n")
	t.Setenv("SHMEM_EDITOR", script)
	t.Setenv("VISUAL", "")
	t.Setenv("EDITOR", "")

	_, aborted, err := editFactContent("content", nil)
	if err != nil || !aborted {
		t.Fatalf("emptied buffer must abort: %v %v", aborted, err)
	}
}
