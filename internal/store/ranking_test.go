package store

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/rankterms"
	"github.com/second-moment-ai/shmem/internal/types"
)

var dropRankIndex = []string{
	`DROP TRIGGER fact_idents_gone_ad`, `DROP TABLE fact_idents`, `DROP TABLE ident_common`,
	`DROP TABLE fact_ident_keys`, `DROP TABLE fact_idents_gone`,
	`DROP TABLE term_df`, `DROP TABLE term_df_pending`, `DROP TABLE rank_index`,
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

// A deleted fact's identifier rows are skipped at once and removed by the
// next indexing transaction, from the fact's key list, with no index on
// fact_idents by rowid. A new fact that reuses the rowid links only
// through its own identifiers.
func TestRankIndex_DeleteClearsRowsByKeyList(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "a", "kept_name in the first fact", ts)
	addFactAt(t, s, "b", "gone_name and kept_name", ts)
	// A write's identifiers wait in ident_pending; merge them.
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	var rid int64
	if err := s.db.QueryRow(`SELECT rowid FROM facts WHERE id = 'b'`).Scan(&rid); err != nil {
		t.Fatal(err)
	}
	count := func(q string, args ...any) int {
		t.Helper()
		var n int
		if err := s.db.QueryRow(q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT count(*) FROM fact_idents WHERE rid = ?`, rid); n != 2 {
		t.Fatalf("fact b has %d identifier rows, want 2", n)
	}
	if n := count(`SELECT length(hs) / 8 FROM fact_ident_keys WHERE rid = ?`, rid); n != 2 {
		t.Fatalf("fact b's key list holds %d hashes, want 2", n)
	}
	if _, err := s.Delete("b"); err != nil {
		t.Fatal(err)
	}
	// Queued, and skipped before it is cleared.
	if n := count(`SELECT count(*) FROM fact_idents_gone WHERE rid = ?`, rid); n != 1 {
		t.Errorf("deleted fact not queued: %d", n)
	}
	if got := identIDs(t, s, "kept name"); !slices.Equal(got, []string{"a"}) {
		t.Errorf("kept_name facts after deleting b = %v, want [a]", got)
	}
	// The rowid of the newest fact is free again: a new fact takes it.
	addFactAt(t, s, "c", "fresh_name only", ts)
	var ridC int64
	if err := s.db.QueryRow(`SELECT rowid FROM facts WHERE id = 'c'`).Scan(&ridC); err != nil {
		t.Fatal(err)
	}
	if ridC != rid {
		t.Logf("rowid not reused (%d, then %d); the reuse half checks nothing", rid, ridC)
	}
	if got := identIDs(t, s, "gone name"); len(got) != 0 {
		t.Errorf("gone_name facts = %v, want none: the deleted fact's rows lead to the new one", got)
	}
	if got := identIDs(t, s, "fresh name"); !slices.Equal(got, []string{"c"}) {
		t.Errorf("fresh_name facts = %v, want [c]", got)
	}
	// The write's indexing cleared the queue and the old rows.
	if n := count(`SELECT count(*) FROM fact_idents_gone`); n != 0 {
		t.Errorf("%d deletes still queued after a write", n)
	}
	if n := count(`SELECT count(*) FROM fact_idents f JOIN ident_common c USING (h)`); n != 0 {
		t.Errorf("%d rows of common identifiers", n)
	}
	if n := count(`SELECT count(*) FROM ident_pending WHERE rid = ?`, ridC); n != 1 {
		t.Errorf("rowid %d has %d pending identifier rows, want the new fact's", ridC, n)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM fact_idents WHERE rid = ?`, ridC); n != 1 {
		t.Errorf("rowid %d has %d identifier rows, want the new fact's 1", ridC, n)
	}
	// A fact deleted while its identifiers are still pending is skipped,
	// and its pending row goes with the next indexing.
	addFactAt(t, s, "d", "pend_name here", ts)
	addFactAt(t, s, "e", "pend_name there", ts)
	if got := identIDs(t, s, "pend name"); !slices.Equal(got, []string{"d", "e"}) {
		t.Fatalf("pend_name facts = %v, want [d e] from ident_pending", got)
	}
	if _, err := s.Delete("d"); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "pend name"); !slices.Equal(got, []string{"e"}) {
		t.Errorf("pend_name facts after deleting d = %v, want [e]", got)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if n := count(`SELECT count(*) FROM ident_pending`) + count(`SELECT count(*) FROM fact_idents_gone`); n != 0 {
		t.Errorf("%d pending or queued rows after IndexRanking(0)", n)
	}
	if got := identIDs(t, s, "pend name"); !slices.Equal(got, []string{"e"}) {
		t.Errorf("pend_name facts after the merge = %v, want [e]", got)
	}
}

// Pending identifiers count toward IdentRowCap as rows would: the
// answer is the same before and after they are merged.
func TestRankIndex_PendingIdentsMatchMerged(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	// Half merged, half pending, then past the cap.
	for i := range IdentRowCap / 2 {
		addFactAt(t, s, fmt.Sprintf("m%02d", i), "note on split_name", ts)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	for i := range IdentRowCap / 2 {
		addFactAt(t, s, fmt.Sprintf("p%02d", i), "note on split_name", ts)
	}
	before := identIDs(t, s, "split name")
	if len(before) != IdentRowCap {
		t.Fatalf("at the cap: %d facts, want %d", len(before), IdentRowCap)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if after := identIDs(t, s, "split name"); !slices.Equal(before, after) {
		t.Errorf("merging changed the answer: %v then %v", before, after)
	}
	addFactAt(t, s, "over", "note on split_name", ts)
	if got := identIDs(t, s, "split name"); !slices.Equal(got, []string{"common"}) {
		t.Errorf("past the cap with one pending: %v, want common", got)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "split name"); !slices.Equal(got, []string{"common"}) {
		t.Errorf("past the cap after the merge: %v, want common", got)
	}
}

// Deletes an older binary makes (it knows nothing of the index; the
// trigger still queues them) are cleared by the idle upkeep too, and
// IndexRanking(0) leaves nothing queued or pending.
func TestRankIndex_UpkeepClearsQueue(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	for i := range 5 {
		addFactAt(t, s, fmt.Sprintf("f%d", i), fmt.Sprintf("note on name_%d", i), ts)
	}
	if _, err := s.db.Exec(`DELETE FROM facts WHERE id IN ('f1', 'f3')`); err != nil {
		t.Fatal(err)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	var gone, keys, pending, rows int
	if err := s.db.QueryRow(`SELECT (SELECT count(*) FROM fact_idents_gone), (SELECT count(*) FROM fact_ident_keys),
		(SELECT value FROM rank_index WHERE name = 'pending'), (SELECT count(*) FROM term_df_pending)`).Scan(&gone, &keys, &pending, &rows); err != nil {
		t.Fatal(err)
	}
	if gone != 0 || keys != 3 || pending != 0 || rows != 0 {
		t.Errorf("after IndexRanking(0): %d queued, %d key lists, pending %d in %d rows; want 0, 3, 0, 0", gone, keys, pending, rows)
	}
	if got := identIDs(t, s, "name 1"); len(got) != 0 {
		t.Errorf("name_1 facts = %v, want none", got)
	}
}

// Small writes add their word counts to term_df_pending; readers see the
// same counts as if they had gone straight to term_df, and a write that
// finds more than rankPendingMax pending (no backfiller merging) merges
// the oldest rankPendingChunk.
func TestRankIndex_PendingWordCounts(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	const per = rankDirectDF - 1 // small batches
	batches := rankPendingMax/per + 1
	pending := func() (n int) {
		if err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for b := range batches {
		var facts []types.Fact
		for i := range per {
			facts = append(facts, types.Fact{
				ID:      types.FactID(fmt.Sprintf("f%02d-%02d", b, i)),
				Content: fmt.Sprintf("batch b%d fact %d shared word", b, i), Source: types.SourceLLM, Timestamp: ts,
			})
		}
		if err := s.AddBatch(facts); err != nil {
			t.Fatal(err)
		}
		n := (b + 1) * per
		st, err := s.TermStats([]string{"shared", fmt.Sprintf("b%d", b), "absent"})
		if err != nil {
			t.Fatal(err)
		}
		if st.Docs != int64(n) || st.DF["shared"] != int64(n) || st.DF[fmt.Sprintf("b%d", b)] != per || st.DF["absent"] != 0 {
			t.Fatalf("after batch %d: TermStats = %+v, want shared in all %d, b%d in %d", b, st, n, b, per)
		}
		if p := pending(); n <= rankPendingMax && p != n {
			t.Fatalf("after batch %d: pending = %d, want %d", b, p, n)
		}
	}
	// Past rankPendingMax the last write merged the oldest batch rows
	// holding at least rankPendingChunk facts: here one batch.
	if p, want := pending(), batches*per-per; p != want {
		t.Errorf("pending past rankPendingMax = %d, want %d", p, want)
	}
	var df int64
	if err := s.db.QueryRow(`SELECT df FROM term_df WHERE h = ?`, rankterms.WordHash("shared")).Scan(&df); err != nil || df != int64(per) {
		t.Errorf("term_df for shared = %d (%v), want the %d merged", df, err, per)
	}
}

// A store with the first layout of the index (a second index on
// fact_idents by rowid, no key lists) has it dropped on open and rebuilt
// by the backfill, counting every fact once.
func TestRankIndex_MigratesFirstLayout(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "a", "edited internal/qa/qa.go", ts)
	addFactAt(t, s, "b", "read src/qa.go again", ts)
	// What the first layout looks like, already indexed.
	for _, stmt := range append(dropRankIndex,
		`CREATE TABLE fact_idents (h INTEGER NOT NULL, rid INTEGER NOT NULL, PRIMARY KEY (h, rid)) WITHOUT ROWID`,
		`CREATE TABLE ident_common (h INTEGER PRIMARY KEY)`,
		`CREATE INDEX idx_fact_idents_rid ON fact_idents(rid)`,
		`CREATE TRIGGER fact_idents_ad AFTER DELETE ON facts BEGIN DELETE FROM fact_idents WHERE rid = old.rowid; END`,
		`CREATE TABLE term_df (h INTEGER PRIMARY KEY, df INTEGER NOT NULL)`,
		`CREATE TABLE rank_index (name TEXT PRIMARY KEY, value INTEGER NOT NULL)`,
		`INSERT INTO fact_idents SELECT 7, rowid FROM facts`,
		`INSERT INTO term_df VALUES (7, 2)`,
		`INSERT INTO rank_index VALUES ('high', 2), ('low', 0), ('docs', 2), ('words', 7)`,
	) {
		if _, err := s.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var legacy int
	if err := s.db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('idx_fact_idents_rid', 'fact_idents_ad')`).Scan(&legacy); err != nil || legacy != 0 {
		t.Errorf("first layout's index and trigger: %d left (%v), want dropped", legacy, err)
	}
	if n := backlog(t, s); n != 2 {
		t.Fatalf("backlog after migrating = %d, want both facts to rebuild", n)
	}
	if st, _ := s.TermStats([]string{"qa"}); st.Docs != 0 || st.DF["qa"] != 0 {
		t.Errorf("TermStats after migrating = %+v, want reset", st)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "qa go"); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("qa.go facts after the rebuild = %v, want [a b]", got)
	}
	if st, _ := s.TermStats([]string{"qa"}); st.Docs != 2 || st.DF["qa"] != 2 {
		t.Errorf("TermStats after the rebuild = %+v, want both facts counted once", st)
	}
	if _, err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "qa go"); !slices.Equal(got, []string{"b"}) {
		t.Errorf("qa.go facts after a delete = %v, want [b]", got)
	}
}

// A queued delete whose fact left no identifier rows, pending row or key
// list (merged with only common identifiers) must still leave the queue:
// otherwise IndexRanking(0) never finishes and a fact that reuses the
// rowid stays hidden.
func TestRankIndex_GoneWithoutKeysClears(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	addFactAt(t, s, "a", "first_name here", ts)
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	// The state the bug left behind: a queued rowid with nothing to clear.
	if _, err := s.db.Exec(`INSERT INTO fact_idents_gone (rid) VALUES (9999)`); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := s.IndexRanking(0); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("IndexRanking(0) did not return with a keyless queued delete")
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_idents_gone`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d deletes still queued", n)
	}
}

// A share event is bookkeeping and never ranked, by either name of its
// kind.
func TestRankIndex_SkipsShareEventsByEitherName(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	rawWrite(t, s.db, "legacy", "an event about fact_idents", `{"kind":"share-event"}`)
	rawWrite(t, s.db, "renamed", "an event about fact_idents", `{"shmem_kind":"share-event"}`)
	rawWrite(t, s.db, "note", "a note about fact_idents", "")
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "fact idents"); !slices.Equal(got, []string{"note"}) {
		t.Errorf("ranked facts = %v, want only the note", got)
	}
}
