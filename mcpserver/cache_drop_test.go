package mcpserver

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

func TestDropCachesUnder(t *testing.T) {
	t.Cleanup(ResetCacheForTests)
	dir := t.TempDir()
	gone := filepath.Join(dir, "users", "alice")
	kept := filepath.Join(dir, "users", "alice-2")
	for _, p := range []string{filepath.Join(gone, "db", "memory.db"), filepath.Join(kept, "db", "memory.db")} {
		if _, err := globalCacheRegistry.get(p, llm.NewMockLLM()); err != nil {
			t.Fatal(err)
		}
	}
	if n := DropCachesUnder(gone); n != 1 {
		t.Errorf("dropped %d, want 1", n)
	}
	globalCacheRegistry.mu.Lock()
	defer globalCacheRegistry.mu.Unlock()
	// Other tests leave entries in the shared registry: look only at ours.
	var mine []string
	for p := range globalCacheRegistry.entries {
		if strings.HasPrefix(p, dir+string(filepath.Separator)) {
			mine = append(mine, p)
		}
	}
	if want := filepath.Join(kept, "db", "memory.db"); len(mine) != 1 || mine[0] != want {
		t.Errorf("entries under the test dir = %v; want only %s", mine, want)
	}
}
