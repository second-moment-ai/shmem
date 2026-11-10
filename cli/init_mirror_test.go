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
