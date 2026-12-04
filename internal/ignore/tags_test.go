package ignore

import (
	"os"
	"path/filepath"
	"testing"
)

// A tag that is not one path component loads no rule file, so a stray
// tag (say, from a repo's .shmem/project) can't pull rules from outside
// root's projects dir.
func TestLoadForTagsInSkipsPathTags(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "root")
	os.MkdirAll(filepath.Join(root, "projects"), 0o700)
	evil := filepath.Join(base, "evil")
	os.MkdirAll(evil, 0o700)
	os.WriteFile(filepath.Join(evil, ".shmemignore"), []byte("d/./\n"), 0o600)

	m, err := LoadForTagsIn(root, "../../evil")
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Rules) != len(Builtin().Rules) {
		t.Fatalf("loaded %d rules, want only the %d built-ins", len(m.Rules), len(Builtin().Rules))
	}
}
