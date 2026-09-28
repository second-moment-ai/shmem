package cli

import (
	"os"
	"path/filepath"
	"testing"
)

// TestHasExistingShmemConfig — fresh HOME has no .env so detection is
// false; planting ~/.shmem/.env flips it true.
func TestHasExistingShmemConfig(t *testing.T) {
	t.Run("fresh home → false", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		if hasExistingShmemConfig() {
			t.Errorf("hasExistingShmemConfig() = true on a fresh HOME; want false")
		}
	})

	t.Run("planted .env → true", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		shmemDir := filepath.Join(dir, ".shmem")
		if err := os.MkdirAll(shmemDir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shmemDir, ".env"), []byte("SHMEM_CALLER_USER=test\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if !hasExistingShmemConfig() {
			t.Errorf("hasExistingShmemConfig() = false with a planted ~/.shmem/.env; want true")
		}
	})
}

// TestInitProjectMarker_NewUser confirms first-ever-init behavior is
// preserved: writes the per-cwd .shmem/project marker so this dir gets
// its own project (the legacy default for users with no prior shmem
// state).
func TestInitProjectMarker_NewUser(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))

	cwd := t.TempDir()
	effective, err := initProjectMarker(cwd, "myproj", false /*isolate*/)
	if err != nil {
		t.Fatalf("initProjectMarker: %v", err)
	}
	if effective != "myproj" {
		t.Errorf("effective project = %q, want %q", effective, "myproj")
	}
	marker := filepath.Join(cwd, ".shmem", "project")
	if data, err := os.ReadFile(marker); err != nil {
		t.Errorf("expected .shmem/project marker at %s, got: %v", marker, err)
	} else if got := string(data); got != "myproj\n" {
		t.Errorf("marker content = %q, want %q", got, "myproj\n")
	}
}

// TestInitProjectMarker_ExistingUserInherits confirms the new
// behavior: when ~/.shmem/.env is present (user has run shmem before),
// initProjectMarker skips creating a fresh per-cwd project and
// instead returns "default" — so subsequent `shmem ask` from cwd
// queries the user's existing facts via the walkup-then-default
// resolver instead of an empty store.
func TestInitProjectMarker_ExistingUserInherits(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	// Plant ~/.shmem/.env to simulate a user who's done init before.
	if err := os.MkdirAll(filepath.Join(home, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".shmem", ".env"),
		[]byte("SHMEM_CALLER_USER=existing@user\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	effective, err := initProjectMarker(cwd, "myproj", false /*isolate*/)
	if err != nil {
		t.Fatalf("initProjectMarker: %v", err)
	}
	if effective != "default" {
		t.Errorf("effective project = %q, want %q (existing-config-mirror)", effective, "default")
	}
	marker := filepath.Join(cwd, ".shmem", "project")
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("expected NO .shmem/project marker (mirror mode); stat err = %v", err)
	}
}

// TestInitProjectMarker_IsolateForcesPerCwd confirms the --isolate
// opt-out: even when ~/.shmem/.env is present, --isolate restores the
// legacy "this cwd is its own project" behavior.
func TestInitProjectMarker_IsolateForcesPerCwd(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	if err := os.MkdirAll(filepath.Join(home, ".shmem"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".shmem", ".env"),
		[]byte("SHMEM_CALLER_USER=existing@user\n"), 0600); err != nil {
		t.Fatal(err)
	}

	cwd := t.TempDir()
	effective, err := initProjectMarker(cwd, "myproj", true /*isolate*/)
	if err != nil {
		t.Fatalf("initProjectMarker: %v", err)
	}
	if effective != "myproj" {
		t.Errorf("effective project = %q, want %q (isolate overrides mirror)", effective, "myproj")
	}
	marker := filepath.Join(cwd, ".shmem", "project")
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("expected .shmem/project marker present under --isolate; stat err = %v", err)
	}
}
