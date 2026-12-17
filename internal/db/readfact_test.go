package db

import (
	"database/sql"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/index"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// readFactDB holds a target fact, weaker matches, and reads of the same
// question (kind=read) that match it best, are newest, and sit next to the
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

			// A filter that names kind decides which kinds come back:
			// the reads when it names read, and nothing else is left out.
			note, err := memDB.Insert("a note on the parquet schema change", types.SourceUser,
				time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC), map[string]string{"kind": "note"})
			if err != nil {
				t.Fatal(err)
			}
			for _, c := range []struct {
				meta types.MetaFilter
				note bool
			}{
				{types.MetaFilter{"kind": {"read"}}, false},
				{types.MetaFilter{"kind": {"read", "note"}}, true},
			} {
				res, err := memDB.Recall("parquet schema change", 10, 0, RecallOptions{Meta: c.meta})
				if err != nil {
					t.Fatal(err)
				}
				want := len(reads)
				if c.note {
					want++
				}
				if len(res.Facts) != want {
					t.Errorf("meta %v: got %v, want the %d reads (and the note: %v)", c.meta, factIDs(res.Facts), len(reads), c.note)
				}
				for _, f := range res.Facts {
					if !reads[f.ID] && (!c.note || f.ID != note) {
						t.Errorf("meta %v: returned %s", c.meta, f.ID)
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
	if _, err := raw.Exec(`DROP INDEX idx_facts_meta_kind`); err != nil {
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

// kind is the caller's key for every value but shmem's own: a fact a
// user tagged with another kind is recalled by default, a filter on that
// kind finds it and not shmem's reads, and a filter on kind=read finds
// the reads alone.
func TestRecallKeepsUserKind(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	mine, err := memDB.Insert("reading list: the parquet format spec", types.SourceUser, ts,
		map[string]string{"kind": "reading-list"})
	if err != nil {
		t.Fatal(err)
	}
	read, err := memDB.Insert("parquet format spec parquet", types.SourceTool, ts.Add(time.Second), readfact.Label(nil))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		meta types.MetaFilter
		want types.FactID
	}{
		{nil, mine},
		{types.MetaFilter{"kind": {"reading-list"}}, mine},
		{types.MetaFilter{"kind": {"read"}}, read},
	} {
		res, err := memDB.Recall("parquet format spec", 10, 0, RecallOptions{Meta: c.meta})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Facts) != 1 || res.Facts[0].ID != c.want {
			t.Errorf("meta %v: got %v, want only %s", c.meta, factIDs(res.Facts), c.want)
		}
	}
}

// devBuildStore turns the store under dir, closed, into one a development
// build left: its reads labelled under the label's earlier key
// (shmem_kind=read) and not kind, the keys beside the label under that
// build's names (shmem_read_tool, shmem_read_query, shmem_read_returned),
// that build's read-label backfill done, and its index on the earlier
// key in place of the one on kind.
func devBuildStore(t *testing.T, dir string) {
	t.Helper()
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, q := range []string{
		`UPDATE facts SET metadata = json_set(json_remove(metadata, '$.kind', '$.read_tool', '$.read_query', '$.read_returned'),
				'$.shmem_kind', 'read', '$.shmem_read_tool', json_extract(metadata, '$.read_tool'),
				'$.shmem_read_query', json_extract(metadata, '$.read_query'),
				'$.shmem_read_returned', json_extract(metadata, '$.read_returned'))
			WHERE json_valid(metadata) AND json_extract(metadata, '$.kind') = 'read'`,
		`DROP TABLE read_kind_backfill`,
		`CREATE TABLE read_label_backfill (done_rid INTEGER NOT NULL)`,
		`DROP INDEX idx_facts_meta_kind`,
		`CREATE INDEX IF NOT EXISTS idx_facts_meta_shmem_kind ON facts(
			json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$."shmem_kind"'))`,
	} {
		if _, err := raw.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
}

// A store a development build labelled shmem_kind=read is relabelled
// kind=read at its first open by this one, whatever the reads' content
// (a typed `shmem ask` is no read capture by content alone): recall
// leaves them out by default, a filter on kind finds them, a reader in
// another account is told the project's size without them, and they are
// not shareable. The earlier key goes, the keys beside it move to their
// current names, and the development build's resume table goes; its
// index stays for this release.
func TestDevBuildReadLabelMovesToKind(t *testing.T) {
	dir := t.TempDir()
	memDB, err := NewMemoryDB(dir, llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	target, err := memDB.Insert("the parquet schema change landed", types.SourceUser, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	reads := map[types.FactID]bool{}
	for i, content := range []string{
		"shmem ask why did the parquet schema change parquet schema change",
		`[mcp__shmem__ask_memory] {"question":"parquet schema change"} parquet schema change`,
	} {
		id, err := memDB.Insert(content, types.SourceUser, base.Add(time.Duration(i+1)*time.Minute),
			readfact.Label(map[string]string{"session_id": "s", readfact.KeyTool: "ask_memory",
				readfact.KeyQuery: "parquet schema change", readfact.KeyReturned: string(target)}))
		if err != nil {
			t.Fatal(err)
		}
		reads[id] = true
	}
	for _, id := range append([]types.FactID{target}, slices.Collect(maps.Keys(reads))...) {
		if _, err := memDB.Store.AddMembership(id, "team", "me", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	if err := memDB.Close(); err != nil {
		t.Fatal(err)
	}
	devBuildStore(t, dir)

	memDB, err = NewMemoryDB(dir, llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for id := range reads {
		f, err := memDB.Store.Get(id)
		if err != nil || f == nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if !readfact.IsRead(f.Metadata) || readfact.Shareable(f.Metadata) || f.Metadata["session_id"] != "s" {
			t.Errorf("%q: metadata %v, want relabelled a read, the rest kept", f.Content, f.Metadata)
		}
		for _, k := range []string{"shmem_kind", "shmem_read_tool", "shmem_read_query", "shmem_read_returned"} {
			if _, ok := f.Metadata[k]; ok {
				t.Errorf("%q: the development build's %s was left on: %v", f.Content, k, f.Metadata)
			}
		}
		if f.Metadata[readfact.KeyTool] != "ask_memory" || f.Metadata[readfact.KeyQuery] != "parquet schema change" ||
			f.Metadata[readfact.KeyReturned] != string(target) {
			t.Errorf("%q: metadata %v, want the development build's read keys under their current names", f.Content, f.Metadata)
		}
	}
	res, err := memDB.Recall("parquet schema change", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) != 1 || res.Facts[0].ID != target {
		t.Errorf("default recall = %v, want only the target", factIDs(res.Facts))
	}
	res, err = memDB.Recall("parquet schema change", 10, 0, RecallOptions{Meta: types.MetaFilter{"kind": {"read"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) != len(reads) {
		t.Errorf("recall of kind=read = %v, want the %d reads", factIDs(res.Facts), len(reads))
	}
	if n, err := memDB.Store.SharedMembershipCount("team"); err != nil || n != 1 {
		t.Errorf("shared count = %d (%v), want 1: the reads left out", n, err)
	}
	ids, err := memDB.Store.MetaIDs(types.MetaFilter{"shmem_kind": {"read"}})
	if err != nil || len(ids) != 0 {
		t.Errorf("facts still labelled under the earlier key: %v (%v)", ids, err)
	}
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	var indexes string
	if err := raw.QueryRow(`SELECT group_concat(name, ',') FROM (SELECT name FROM sqlite_master
		WHERE type = 'index' AND name LIKE 'idx_facts_meta_%' ORDER BY name)`).Scan(&indexes); err != nil {
		t.Fatal(err)
	}
	// The earlier key's index stays for the release that still moves the
	// label off it, as the development build left it.
	if indexes != "idx_facts_meta_kind,idx_facts_meta_shmem_kind" {
		t.Errorf("metadata indexes = %q, want idx_facts_meta_kind and idx_facts_meta_shmem_kind", indexes)
	}
	var backfills string
	if err := raw.QueryRow(`SELECT IFNULL(group_concat(name, ','), '') FROM (SELECT name FROM sqlite_master
		WHERE type = 'table' AND name LIKE 'read_%_backfill' ORDER BY name)`).Scan(&backfills); err != nil {
		t.Fatal(err)
	}
	if backfills != "read_kind_backfill" {
		t.Errorf("read-label backfill tables = %q, want only read_kind_backfill", backfills)
	}
}

// A read a development build labelled shmem_kind=read that reaches a
// store after its one-time relabel (a sync pull, a replicated write) is
// labelled kind=read by the write: default recall leaves it out, a
// filter on kind finds it, and it is not shareable.
func TestDevBuildReadAfterTheRelabel(t *testing.T) {
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	target, err := memDB.Insert("the parquet schema change landed", types.SourceUser, base, nil)
	if err != nil {
		t.Fatal(err)
	}
	read, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(),
		Content: "shmem ask why did the parquet schema change parquet schema change", Source: types.SourceTool,
		Timestamp: base.Add(time.Minute), Metadata: map[string]string{"shmem_kind": "read", "session_id": "s"}})
	if err != nil {
		t.Fatal(err)
	}
	f, err := memDB.Store.Get(read)
	if err != nil || f == nil {
		t.Fatalf("get %s: %v", read, err)
	}
	if !readfact.IsRead(f.Metadata) || readfact.Shareable(f.Metadata) || f.Metadata["shmem_kind"] != "" {
		t.Errorf("metadata %v, want labelled kind=read with the earlier key off", f.Metadata)
	}
	res, err := memDB.Recall("parquet schema change", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) != 1 || res.Facts[0].ID != target {
		t.Errorf("default recall = %v, want only the target", factIDs(res.Facts))
	}
	res, err = memDB.Recall("parquet schema change", 10, 0, RecallOptions{Meta: types.MetaFilter{"kind": {"read"}}})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) != 1 || res.Facts[0].ID != read {
		t.Errorf("recall of kind=read = %v, want the read", factIDs(res.Facts))
	}
}
