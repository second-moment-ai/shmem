package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Hooks used to swallow every error so they never interrupted the agent.
// That let a beta user's capture stay dead for two months with nothing
// anywhere reporting it — the only component that knew had been told to
// keep quiet.
//
// The line these tests pin: a *failure* is loud, a *deliberate skip* is
// silent. Getting that boundary wrong in either direction is bad — a
// silent failure is the original bug, and a loud skip would make normal
// operation (incognito, drop rules) look broken.

// captureStderr lives in import_cursor_test.go.

func TestSaveToMemory_UnwritableStoreFailsLoudly(t *testing.T) {
	// Point the store at a path that cannot be opened as a directory:
	// a regular file. db.Open must fail, and the hook must say so.
	blocker := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(blocker, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_TREE_PATH", blocker)
	t.Setenv("SHMEM_ROOT", t.TempDir())

	var err error
	out := captureStderr(t, func() {
		err = saveToMemory("a captured turn worth remembering", types.SourceUser, t.TempDir(), "claude-code", "")
	})

	if err == nil {
		t.Error("an unwritable store must return an error so the hook exits non-zero")
	}
	if !strings.Contains(out, "capture failed") {
		t.Errorf("failure must be reported on stderr; got %q", out)
	}
	// The message has to name the path — "it broke" is not actionable.
	if !strings.Contains(out, blocker) {
		t.Errorf("failure message should name the store path; got %q", out)
	}
}

// Incognito is a deliberate suppression. Nothing is wrong, so nothing
// should be said.
func TestSaveToMemory_IncognitoIsSilent(t *testing.T) {
	t.Setenv("SHMEM_INCOGNITO", "1")
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "store"))
	t.Setenv("SHMEM_ROOT", t.TempDir())

	var err error
	out := captureStderr(t, func() {
		err = saveToMemory("secret session content", types.SourceUser, t.TempDir(), "claude-code", "")
	})
	if err != nil {
		t.Errorf("incognito is not a failure: %v", err)
	}
	if out != "" {
		t.Errorf("incognito must stay silent; got %q", out)
	}
}

// A .shmemignore drop rule firing is the feature working, not a fault.
// This is the branch most at risk of becoming noisy, since it arrives as
// a non-nil error from Apply.
func TestSaveToMemory_DropRuleIsSilent(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"),
		[]byte("d/BEGIN RSA PRIVATE KEY/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "store"))

	var err error
	out := captureStderr(t, func() {
		err = saveToMemory("-----BEGIN RSA PRIVATE KEY-----", types.SourceUser, t.TempDir(), "claude-code", "")
	})
	if err != nil {
		t.Errorf("a drop rule is a deliberate skip, not a failure: %v", err)
	}
	if out != "" {
		t.Errorf("a drop rule must stay silent; got %q", out)
	}
}

// The overwhelmingly common path must not have gained any output.
func TestSaveToMemory_SuccessIsSilent(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "store"))

	var err error
	out := captureStderr(t, func() {
		err = saveToMemory("an ordinary captured turn", types.SourceUser, t.TempDir(), "claude-code", "")
	})
	if err != nil {
		t.Fatalf("a normal capture should succeed: %v", err)
	}
	if out != "" {
		t.Errorf("a successful capture must print nothing; got %q", out)
	}
}

// A malformed .shmemignore is a real misconfiguration — the user thinks
// they have redaction rules and they don't. That must be loud.
func TestSaveToMemory_BrokenIgnoreFileFailsLoudly(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"),
		[]byte("d/[unclosed-character-class/\n"), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_TREE_PATH", filepath.Join(t.TempDir(), "store"))

	var err error
	out := captureStderr(t, func() {
		err = saveToMemory("some content", types.SourceUser, t.TempDir(), "claude-code", "")
	})
	if err == nil {
		t.Error("an unparseable .shmemignore must not be ignored — redaction silently stops working")
	}
	if !strings.Contains(out, "capture failed") {
		t.Errorf("expected a loud failure; got %q", out)
	}
}
