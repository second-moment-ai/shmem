package cli

import (
	"testing"
)

func TestMaybeSpawnViewUpdateIsOptInAndDebounced(t *testing.T) {
	spawns := 0
	orig := spawnViewUpdate
	spawnViewUpdate = func() error { spawns++; return nil }
	t.Cleanup(func() { spawnViewUpdate = orig })
	dir := t.TempDir()

	t.Setenv("SHMEM_VIEW", "")
	maybeSpawnViewUpdate(dir)
	if spawns != 0 {
		t.Fatalf("spawned with the view off")
	}

	t.Setenv("SHMEM_VIEW", "1")
	maybeSpawnViewUpdate(dir)
	maybeSpawnViewUpdate(dir)
	if spawns != 1 {
		t.Errorf("spawns = %d, want 1 within the interval", spawns)
	}
}
