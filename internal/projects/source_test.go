package projects

import (
	"os"
	"path/filepath"
	"testing"
)

func TestResolveProjectWithSource(t *testing.T) {
	marked := t.TempDir()
	if err := os.MkdirAll(filepath.Join(marked, ".shmem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(marked, ".shmem", "project"), []byte("billing\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	sub := filepath.Join(marked, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	unmarked := t.TempDir()

	cases := []struct {
		name, cwd, defaultEnv, legacyEnv string
		want                             string
		src                              ProjectSource
	}{
		{"marker wins over env", sub, "global", "", "billing", SourceMarker},
		{"SHMEM_DEFAULT_PROJECT", unmarked, "global", "", "global", SourceEnv},
		{"deprecated SHMEM_PROJECT", unmarked, "", "legacy", "legacy", SourceEnv},
		{"fallback", unmarked, "", "", DefaultProject, SourceFallback},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SHMEM_DEFAULT_PROJECT", c.defaultEnv)
			t.Setenv("SHMEM_PROJECT", c.legacyEnv)
			name, src := ResolveProjectWithSource(c.cwd)
			if name != c.want || src != c.src {
				t.Fatalf("ResolveProjectWithSource = (%q, %q), want (%q, %q)", name, src, c.want, c.src)
			}
			if got := GetCurrentProjectFromCwd(c.cwd); got != name {
				t.Fatalf("GetCurrentProjectFromCwd = %q, want %q", got, name)
			}
		})
	}
}
