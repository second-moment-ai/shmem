package db

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// readFactDB holds a target fact, weaker matches, and reads of the same
// question (shmem_kind=read) that match it best, are newest, and sit next to the
// target in time, so every candidate source would offer them first.
func readFactDB(t *testing.T, threshold int) (memDB *MemoryDB, target types.FactID, reads map[types.FactID]bool) {
	t.Helper()
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = threshold
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	memDB.embeddingIndex = index.NewPersistentEmbeddingIndex(topicEmbedder{[]string{"parquet"}}, memDB.Store)

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range 20 {
		if _, err := memDB.Insert("a parquet note "+strings.Repeat("filler ", i+3), types.SourceUser,
			base.Add(time.Duration(i)*time.Minute), nil); err != nil {
			t.Fatal(err)
		}
	}
	target, err = memDB.Insert("parquet schema change landed", types.SourceUser, base.Add(time.Hour), nil)
	if err != nil {
		t.Fatal(err)
	}
	reads = map[types.FactID]bool{}
	for i := range 6 {
		id, err := memDB.Insert(`[mcp__shmem__ask_memory] {"question":"parquet schema change"} parquet schema change parquet schema`,
			types.SourceTool, base.Add(time.Hour+time.Duration(i+1)*time.Second), readfact.Label(nil))
		if err != nil {
			t.Fatal(err)
		}
		reads[id] = true
	}
	if _, err := memDB.Insert("[share-event] share parquet schema change", types.SourceTool, base.Add(2*time.Hour),
		map[string]string{"kind": "share-event"}); err != nil {
		t.Fatal(err)
	}
	return memDB, target, reads
}

// Recall leaves read facts out by default, though they are the best match
// for every index, both below and above FullScanThreshold; they take no
// candidate slot from the fact they were answered from; and a filter on
// the label returns them, and only them.
func TestRecallExcludesReadFacts(t *testing.T) {
	for _, tc := range []struct {
		name      string
		threshold int
	}{
		{"index-backed", 10},
		{"full scan", 100000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memDB, target, reads := readFactDB(t, tc.threshold)

			// "when" makes the query temporal: recency candidates and
			// expansion around the anchors, which sit next to the reads.
			for _, q := range []string{"parquet schema change", "when did the parquet schema change"} {
				for _, budget := range []int{0, 10000} {
					res, err := memDB.Recall(q, 1, budget)
					if err != nil {
						t.Fatal(err)
					}
					if len(res.Facts) != 1 || res.Facts[0].ID != target {
						t.Errorf("%q budget %d: got %v, want only the target", q, budget, factIDs(res.Facts))
					}
					res, err = memDB.Recall(q, 10, budget)
					if err != nil {
						t.Fatal(err)
					}
					if len(res.Facts) != 10 {
						t.Errorf("%q budget %d: got %d facts, want 10", q, budget, len(res.Facts))
					}
					for _, f := range res.Facts {
						if reads[f.ID] || readfact.IsRead(f.Metadata) || f.Metadata["kind"] == "share-event" {
							t.Errorf("%q budget %d: returned %s (%v)", q, budget, f.ID, f.Metadata)
						}
					}
				}
			}

			for _, meta := range []types.MetaFilter{
				{"shmem_kind": {"read"}},
				{"shmem_kind": {"read", "note"}},
			} {
				res, err := memDB.Recall("parquet schema change", 10, 0, RecallOptions{Meta: meta})
				if err != nil {
					t.Fatal(err)
				}
				if len(res.Facts) != len(reads) {
					t.Errorf("meta %v: got %v, want the %d reads", meta, factIDs(res.Facts), len(reads))
				}
				for _, f := range res.Facts {
					if !reads[f.ID] {
						t.Errorf("meta %v: returned non-read %s", meta, f.ID)
					}
				}
			}
		})
	}
}

func factIDs(facts []types.Fact) string {
	ids := make([]string, len(facts))
	for i, f := range facts {
		ids[i] = string(f.ID)
	}
	return fmt.Sprint(ids)
}

// A store opened read-only without the label's index (last written by a
// shmem from before it) still leaves reads out of recall: the searches
// skip the exclusion before their cuts, and the final selection applies
// it exactly.
func TestRecallExcludesReadFacts_ReadOnlyWithoutIndex(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := t.TempDir()
	memDB, err := NewMemoryDB(dir, llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	target, err := memDB.Insert("parquet schema change landed", types.SourceUser, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 4 {
		if _, err := memDB.Insert("parquet schema change parquet schema", types.SourceTool,
			base.Add(time.Duration(i+1)*time.Second), readfact.Label(nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := memDB.Close(); err != nil {
		t.Fatal(err)
	}
	storeDir := filepath.Join(dir, "facts")
	raw, err := sql.Open("sqlite", filepath.Join(storeDir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`DROP INDEX idx_facts_meta_shmem_kind`); err != nil {
		t.Fatal(err)
	}
	raw.Close()
	entries, err := os.ReadDir(storeDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if !e.IsDir() {
			if err := os.Chmod(filepath.Join(storeDir, e.Name()), 0400); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Chmod(storeDir, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = os.Chmod(storeDir, 0700)
		for _, e := range entries {
			_ = os.Chmod(filepath.Join(storeDir, e.Name()), 0600)
		}
	})

	memDB, err = NewMemoryDB(dir, llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if !memDB.Store.ReadOnly() {
		t.Fatal("precondition: store should open read-only")
	}
	res, err := memDB.Recall("parquet schema change", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) != 1 || res.Facts[0].ID != target {
		t.Errorf("got %v, want only the target", factIDs(res.Facts))
	}
}

// kind is the user's key: a fact a user tagged kind=read is recalled by
// default, and a filter on kind finds it, not shmem's reads.
func TestRecallKeepsUserKindRead(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mine, err := memDB.Insert("reading list: the parquet format spec", types.SourceUser, ts,
		map[string]string{"kind": "read"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.Insert("parquet format spec parquet", types.SourceTool, ts.Add(time.Second), readfact.Label(nil)); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []RecallOptions{{}, {Meta: types.MetaFilter{"kind": {"read"}}}} {
		res, err := memDB.Recall("parquet format spec", 10, 0, opts)
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Facts) != 1 || res.Facts[0].ID != mine {
			t.Errorf("meta %v: got %v, want only the user's fact", opts.Meta, factIDs(res.Facts))
		}
	}
}
