package mcpserver

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	scopemode "github.com/second-moment-ai/shmem/internal/scope"
)

// On a scoped machine the memory tools write only from a folder on the
// list, or into a project on it.
func TestScopedMode_LocalWrites(t *testing.T) {
	closeCachesOnCleanup(t)
	home := t.TempDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(home, ".shmem"))
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	listed := filepath.Join(home, "work", "api")
	elsewhere := filepath.Join(home, "scratch")
	for _, d := range []string{listed, elsewhere} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := scopemode.Enable(); err != nil {
		t.Fatal(err)
	}
	if err := scopemode.Add("api", listed); err != nil {
		t.Fatal(err)
	}
	l := newTestLLM()

	t.Chdir(elsewhere)
	if _, err := addMemory(l, "a note from an unlisted folder", "user"); !errors.Is(err, errOutOfScope) {
		t.Fatalf("add from an unlisted folder: err = %v, want errOutOfScope", err)
	}
	if _, err := AddMemory(l, RequestScope{Project: "other"}, "a note for an unlisted project", "user", GetCallerIdentity()); !errors.Is(err, errOutOfScope) {
		t.Fatalf("add to an unlisted project: err = %v, want errOutOfScope", err)
	}
	if _, err := AddMemoryBatch(l, RequestScope{}, []BatchAddFact{{Content: "a batch from an unlisted folder"}}, GetCallerIdentity()); !errors.Is(err, errOutOfScope) {
		t.Fatalf("batch from an unlisted folder: err = %v, want errOutOfScope", err)
	}
	if _, err := AddMemory(l, RequestScope{Project: "api"}, "a note for a listed project", "user", GetCallerIdentity()); err != nil {
		t.Fatalf("add to a listed project: %v", err)
	}
	// From an unlisted folder a batch still files the facts that name a
	// listed project, and leaves out the ones that name none.
	mixed, err := AddMemoryBatch(l, RequestScope{}, []BatchAddFact{
		{Content: "a batch fact naming a listed project", Project: "api"},
		{Content: "a batch fact naming no project"},
	}, GetCallerIdentity())
	if err != nil {
		t.Fatalf("batch naming a listed project, from an unlisted folder: %v", err)
	}
	if mixed.Stored != 1 || mixed.Skipped != 1 {
		t.Errorf("batch from an unlisted folder: stored %d, skipped %d; want 1 and 1", mixed.Stored, mixed.Skipped)
	}

	t.Chdir(listed)
	if _, err := addMemory(l, "a note from the listed folder", "user"); err != nil {
		t.Fatalf("add from the listed folder: %v", err)
	}
	out, err := AddMemoryBatch(l, RequestScope{}, []BatchAddFact{
		{Content: "a batch fact for this project"},
		{Content: "a batch fact for an unlisted project", Project: "other"},
	}, GetCallerIdentity())
	if err != nil {
		t.Fatalf("batch from the listed folder: %v", err)
	}
	if out.Stored != 1 || out.Skipped != 1 {
		t.Errorf("batch: stored %d, skipped %d; want 1 and 1", out.Stored, out.Skipped)
	}

	// A server holding an account's store is not a machine in scoped mode.
	if _, err := writeProjectTag(RequestScope{Root: t.TempDir(), User: "alice", Project: "other"}); err != nil {
		t.Errorf("a server-side write was checked against this machine's list: %v", err)
	}
}
