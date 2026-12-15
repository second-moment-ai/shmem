package staging

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Reads are never nominated: the scan's and distillation's window leaves
// them out, as it does share events, so no rule can propose sharing one.
// An older read is left out before the store labels it, by its content.
func TestGatherLeavesOutReads(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "db")
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	for i, f := range []types.Fact{
		{ID: "work", Content: "Fixed the burst clamp", Source: types.SourceUser},
		{ID: "read", Content: "[mcp__shmem__ask_memory] {\"question\":\"clamp?\"}\nBurst", Source: types.SourceTool,
			Metadata: readfact.Label(nil)},
		// A read the store has yet to label is left out by its content.
		{ID: "unlabelled", Content: "[Bash] shmem query clamp\n- fact 1", Source: types.SourceTool},
	} {
		f.Timestamp = now.Add(time.Duration(i) * time.Second)
		f.CallerUser = "dan"
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Save()
	memDB.Close()

	facts, err := GatherFacts(dbPath, now.Add(-time.Hour), 100, "", "dan")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 1 || facts[0].ID != "work" {
		t.Errorf("gathered %v, want only the work fact", facts)
	}
}
