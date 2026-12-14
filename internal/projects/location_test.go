package projects

import (
	"path/filepath"
	"testing"
)

func TestLocationOf(t *testing.T) {
	root := t.TempDir()
	other := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_TREE_PATH", "")

	t.Setenv("SHMEM_DB_PATH", "")
	if got := LocationOf(root).FactDBPath(); got != filepath.Join(root, "db") {
		t.Errorf("no override: fact db = %q, want root/db", got)
	}

	override := filepath.Join(t.TempDir(), "scratch")
	t.Setenv("SHMEM_DB_PATH", override)
	if got := LocationOf(root).FactDBPath(); got != override {
		t.Errorf("own root with override: fact db = %q, want %q", got, override)
	}
	if got := LocationOf(other).FactDBPath(); got != filepath.Join(other, "db") {
		t.Errorf("another account's root: fact db = %q, want its own db", got)
	}
	if got := LocationOf(root); got.LedgerPath() != filepath.Join(root, "shares.db") {
		t.Errorf("ledger path = %q, want it under the root", got.LedgerPath())
	}
	if got := LocationOf(""); got.Root != "" || got.DBPath != "" {
		t.Errorf("empty root resolved to %+v, want empty", got)
	}
	if got, want := ActiveLocation(), LocationOf(root); got != want {
		t.Errorf("ActiveLocation = %+v, want %+v", got, want)
	}
}
