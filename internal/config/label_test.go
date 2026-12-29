package config

import (
	"path/filepath"
	"testing"
)

// A message that names a file in the root names the one this process
// reads: ~/.shmem/... under the default root, the real path under
// SHMEM_ROOT, with the home directory written as ~ either way.
func TestRootLabel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	tilde := func(elem ...string) string {
		return "~" + string(filepath.Separator) + filepath.Join(elem...)
	}

	t.Setenv("SHMEM_ROOT", "")
	if got, want := EnvFileLabel(), tilde(".shmem", ".env"); got != want {
		t.Errorf("default root: EnvFileLabel() = %q, want %q", got, want)
	}
	if got, want := RootLabel(".sync", "state.json"), tilde(".shmem", ".sync", "state.json"); got != want {
		t.Errorf("default root: RootLabel = %q, want %q", got, want)
	}

	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if got, want := EnvFileLabel(), filepath.Join(root, ".env"); got != want {
		t.Errorf("another root: EnvFileLabel() = %q, want %q", got, want)
	}
	if got, want := RootLabel("db"), filepath.Join(root, "db"); got != want {
		t.Errorf("another root: RootLabel(db) = %q, want %q", got, want)
	}

	t.Setenv("SHMEM_ROOT", filepath.Join(home, "sandboxes", "one"))
	if got, want := RootLabel("remotes.json"), tilde("sandboxes", "one", "remotes.json"); got != want {
		t.Errorf("a root under home: RootLabel = %q, want %q", got, want)
	}
	if got := TildePath(home); got != "~" {
		t.Errorf("TildePath(home) = %q, want ~", got)
	}
}
