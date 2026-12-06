package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

var dropRankIndex = []string{
	`DROP TRIGGER fact_idents_ad`, `DROP TABLE fact_idents`, `DROP TABLE ident_common`,
	`DROP TABLE term_df`, `DROP TABLE rank_index`,
}

func identIDs(t *testing.T, s *FactStore, ident string) []string {
	t.Helper()
	ids, common, err := s.IdentFacts(ident, 100)
	if err != nil {
		t.Fatal(err)
	}
	if common {
		return []string{"common"}
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	slices.Sort(out)
	return out
}

func backlog(t *testing.T, s *FactStore) int {
	t.Helper()
	n, err := s.RankBacklog()
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// A write indexes its facts' identifiers and words before it returns, and
// a delete takes the fact's identifiers with it.
func TestRankIndex_WriteAndDelete(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "a", "edited internal/qa/qa.go for #392", ts)
	if err := s.AddBatch([]types.Fact{
		{ID: "b", Content: "review of #392: qa.go looks fine", Source: types.SourceLLM, Timestamp: ts},
		{ID: "c", Content: "opened /home/user/repo/internal/qa/qa.go", Source: types.SourceLLM, Timestamp: ts},
	}); err != nil {
		t.Fatal(err)
	}
	if n := backlog(t, s); n != 0 {
		t.Fatalf("backlog after writes = %d, want 0", n)
	}
	if got := identIDs(t, s, "#392"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("#392 facts = %v, want [a b]", got)
	}
	// The absolute path is indexed under its tails, so it links to the
	// relative one.
	if got := identIDs(t, s, "internal qa qa go"); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("internal/qa/qa.go facts = %v, want [a c]", got)
	}
	st, err := s.TermStats([]string{"qa", "review", "absent"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Docs != 3 || st.DF["qa"] != 3 || st.DF["review"] != 1 || st.DF["absent"] != 0 || st.AvgWords <= 0 {
		t.Errorf("TermStats = %+v, want 3 docs, qa in 3, review in 1, absent in 0", st)
	}

	if _, err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "#392"); !slices.Equal(got, []string{"b"}) {
		t.Errorf("#392 facts after deleting a = %v, want [b]", got)
	}
}

// olderStore returns the directory of a store whose n facts were written
// before the ranking index existed, as "old-000" (oldest) onwards.
func olderStore(t *testing.T, n int) string {
	t.Helper()
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range dropRankIndex {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("teardown %q: %v", stmt, err)
		}
	}
	// What an older binary writes: no ranking index to keep.
	s.noRankIndex = true
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range n {
		facts = append(facts, types.Fact{
			ID: types.FactID(fmt.Sprintf("old-%03d", i)), Source: types.SourceLLM, Timestamp: ts,
			Content: fmt.Sprintf("step %d touched file_%03d and shared_name", i, i),
		})
	}
	if err := s.AddBatch(facts); err != nil {
		t.Fatal(err)
	}
	s.Close()
	return dir
}

// A store written before the index existed is backfilled newest first, a
// budget at a time, while new writes are indexed at once; once the
// backfill is done every fact is counted exactly once.
func TestRankIndex_BackfillOlderStore(t *testing.T) {
	const old = 2*rankIndexBatch + 7
	dir := olderStore(t, old)
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	if n := backlog(t, s); n != old {
		t.Fatalf("backlog after upgrade = %d, want %d", n, old)
	}
	// A new write is indexed at once, ahead of the backlog.
	saved := RankIndexWriteBudget
	RankIndexWriteBudget = time.Nanosecond
	addFactAt(t, s, "new", "new fact on shared_name", ts)
	RankIndexWriteBudget = saved
	if got := identIDs(t, s, "file 001"); len(got) != 0 {
		t.Fatalf("oldest fact indexed before the backfill reached it: %v", got)
	}
	if got := identIDs(t, s, "shared name"); !slices.Contains(got, "new") {
		t.Fatalf("new fact not indexed at write: %v", got)
	}
	// One budgeted pass: the newest of the old facts first.
	more, err := s.IndexRanking(time.Nanosecond)
	if err != nil || !more {
		t.Fatalf("budgeted pass = %v, %v; want more left", more, err)
	}
	// A spent budget stops the call after the smallest batch, not a
	// full one: the write lock is held a batch at a time.
	if n := backlog(t, s); n != old-rankIndexMinBatch {
		t.Errorf("backlog after a budgeted pass = %d, want %d: one smallest batch", n, old-rankIndexMinBatch)
	}
	if got := identIDs(t, s, fmt.Sprintf("file %03d", old-1)); len(got) != 1 {
		t.Errorf("newest old fact not backfilled first: %v", got)
	}
	if got := identIDs(t, s, "file 000"); len(got) != 0 {
		t.Errorf("oldest fact backfilled in the first pass: %v", got)
	}
	if more, err := s.IndexRanking(0); err != nil || more {
		t.Fatalf("unbounded pass = %v, %v; want done", more, err)
	}
	if n := backlog(t, s); n != 0 {
		t.Fatalf("backlog after backfill = %d, want 0", n)
	}
	if got := identIDs(t, s, "file 000"); !slices.Equal(got, []string{"old-000"}) {
		t.Errorf("oldest fact after backfill = %v", got)
	}
	st, err := s.TermStats([]string{"step", "shared"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Docs != old+1 || st.DF["step"] != old || st.DF["shared"] != old+1 {
		t.Errorf("TermStats = %+v, want every fact counted once (%d docs)", st, old+1)
	}
	// Indexing again finds nothing to count twice.
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if st2, _ := s.TermStats([]string{"step"}); st2.Docs != st.Docs || st2.DF["step"] != st.DF["step"] {
		t.Errorf("second pass changed the counts: %+v then %+v", st, st2)
	}
}

// rawWrite inserts a fact the way an older binary does, knowing nothing
// of the ranking index: it arrives, but is not indexed.
func rawWrite(t *testing.T, db *sql.DB, id, content, metadata string) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO facts (id, content, source, timestamp, metadata) VALUES (?, ?, 'llm', '2026-03-01T12:00:00Z', NULLIF(?, ''))`, id, content, metadata); err != nil {
		t.Fatal(err)
	}
}

// Facts an older binary writes into an upgraded store (the tables and
// triggers exist, but it knows nothing of them) wait for the backfill: a
// later write indexes only as many arrivals as it added, so it never
// takes on the backlog. Bookkeeping is never indexed.
func TestRankIndex_OlderBinaryWrites(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rawWrite(t, s.db, "raw", "raw write of fact_idents", "")
	rawWrite(t, s.db, "ev", "shared fact_idents", `{"kind":"share-event"}`)
	rawWrite(t, s.db, "raw2", "second raw write of fact_idents", "")
	if n := backlog(t, s); n != 3 {
		t.Fatalf("backlog = %d, want the 3 raw writes", n)
	}
	// One fact written, one arrival indexed: the oldest waiting.
	addFactAt(t, s, "new", "a note", time.Now())
	if n := backlog(t, s); n != 3 {
		t.Fatalf("backlog after a one-fact write = %d, want 3: the write indexes one arrival", n)
	}
	if got := identIDs(t, s, "fact idents"); !slices.Equal(got, []string{"raw"}) {
		t.Errorf("fact_idents facts = %v, want [raw]", got)
	}
	// The write left a backlog, so it wakes this process's backfill.
	select {
	case <-s.mu.act.wakeC:
	default:
		t.Error("a write that left a backlog did not wake the backfill")
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "fact idents"); !slices.Equal(got, []string{"raw", "raw2"}) {
		t.Errorf("fact_idents facts = %v, want [raw raw2] (no share event)", got)
	}
	// A write that indexes exactly its own facts leaves nothing to wake for.
	addFactAt(t, s, "new2", "another note", time.Now())
	select {
	case <-s.mu.act.wakeC:
		t.Error("a write with no backlog woke the backfill")
	default:
	}
}

// A write on a store that predates the index indexes its own facts and
// leaves the old ones alone.
func TestRankIndex_WriteLeavesOldBacklog(t *testing.T) {
	const old = 40
	s, err := Open(olderStore(t, old))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	if err := s.AddBatch([]types.Fact{
		{ID: "n1", Content: "new one", Source: types.SourceLLM, Timestamp: ts},
		{ID: "n2", Content: "new two", Source: types.SourceLLM, Timestamp: ts},
	}); err != nil {
		t.Fatal(err)
	}
	if n := backlog(t, s); n != old {
		t.Errorf("backlog = %d, want the %d old facts untouched", n, old)
	}
	if st, _ := s.TermStats(nil); st.Docs != 2 {
		t.Errorf("indexed %d facts, want the write's 2", st.Docs)
	}
}

// A read-only store that predates the index answers empty, without error.
func TestRankIndex_ReadOnlyOlderStore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "a", "fact_idents here", time.Now())
		for _, stmt := range dropRankIndex {
			if _, err := st.db.Exec(stmt); err != nil {
				t.Fatal(err)
			}
		}
	})
	st, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if more, err := st.IndexRanking(0); err != nil || more {
		t.Errorf("IndexRanking = %v, %v; want nothing to do", more, err)
	}
	if ids, _, err := st.IdentFacts("fact idents", 10); err != nil || len(ids) != 0 {
		t.Errorf("IdentFacts = %v, %v; want none", ids, err)
	}
	if ts, err := st.TermStats([]string{"here"}); err != nil || ts.Docs != 0 {
		t.Errorf("TermStats = %+v, %v; want zero", ts, err)
	}
}

// An identifier in more than IdentRowCap facts keeps no rows: it is
// common, links nothing, and stays common.
func TestRankIndex_CommonIdentifiers(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range IdentRowCap + 1 {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("f%03d", i)), Content: fmt.Sprintf("note %d on everywhere_name", i), Source: types.SourceLLM, Timestamp: ts})
	}
	if err := s.AddBatch(facts[:IdentRowCap]); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "everywhere name"); len(got) != IdentRowCap {
		t.Fatalf("at the cap: %d facts, want %d", len(got), IdentRowCap)
	}
	if err := s.AddBatch(facts[IdentRowCap:]); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "everywhere name"); !slices.Equal(got, []string{"common"}) {
		t.Fatalf("over the cap: %v, want common", got)
	}
	var rows int
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_idents`).Scan(&rows); err != nil || rows != 0 {
		t.Errorf("fact_idents holds %d rows (%v), want the common identifier's gone", rows, err)
	}
	if _, err := s.Delete("f000"); err != nil {
		t.Fatal(err)
	}
	addFactAt(t, s, "late", "late everywhere_name", ts)
	if got := identIDs(t, s, "everywhere name"); !slices.Equal(got, []string{"common"}) {
		t.Errorf("after a delete: %v, want still common", got)
	}
}

// With nothing to index, indexing writes nothing: an ask must not
// invalidate other processes' caches of the store (internal/db/cache.go).
func TestRankIndex_IdleWritesNothing(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addFactAt(t, s, "a", "note on fact_idents", time.Now())
	// The backfill's last, empty pass moves its cursor to 0 once.
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	obs, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	dataVersion := func() int {
		var v int
		if err := obs.QueryRow("PRAGMA data_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := dataVersion()
	for range 3 {
		if _, err := s.IndexRanking(0); err != nil {
			t.Fatal(err)
		}
	}
	if after := dataVersion(); after != before {
		t.Errorf("idle indexing bumped data_version %d → %d", before, after)
	}
	// The observer does see a write.
	addFactAt(t, s, "b", "another note", time.Now())
	if after := dataVersion(); after == before {
		t.Error("a write did not bump data_version: the check above proves nothing")
	}
}
