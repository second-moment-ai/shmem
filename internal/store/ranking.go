package store

import (
	"context"
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/second-moment-ai/shmem/internal/rankterms"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// The ranking index holds what the model-free ranking stages of ask read
// from the whole store, kept up to date as facts arrive so no question has
// to scan the store for it:
//
//   - fact_idents: each fact's identifiers (rankterms.IndexKeys, stored
//     by rankterms.WordHash of the key), so the facts sharing a rare one
//     can be found in one lookup. Only rare identifiers are worth a row:
//     once an identifier is in more than IdentRowCap facts it moves to
//     ident_common and its rows go, so the paths and names a store
//     mentions everywhere cost one row each, not one per fact;
//   - term_df: how many facts each word appears in (by rankterms.WordHash,
//     over the first rankterms.ScanChars bytes of each fact), with the
//     number of facts counted and their total words in rank_index, for
//     the reranker's BM25.
//
// They are side tables, like fact_times: the facts table is unchanged, so
// an older binary keeps working on the same store. The words and
// identifiers are read by Go code, which a trigger cannot run, so facts are
// indexed in arrival order (fact_arrivals.seq) behind two cursors kept in
// rank_index:
//
//   - "high": facts that arrived after the index was created are indexed
//     through this seq. Each write indexes as many arrivals as it added,
//     within RankIndexWriteBudget, which in the usual case are its own
//     facts (see indexRankingAfterWrite).
//   - "low": facts that were already in the store are backfilled newest
//     first, down from this seq to 0, so the recent facts questions most
//     often ask about are covered first.
//
// What a write leaves (a large import past its budget, facts an older
// binary wrote, the whole store when it predates the index) is the
// backlog. Asks never index it: ranking reads whatever is indexed. The
// idle backfiller of a long-running process works through it while
// nothing else uses the store (rank_backfill.go), and shmem admin embed
// does it all at once (IndexRanking).
//
// fact_idents loses a fact's rows when the fact is deleted, by trigger, so
// links never lead to a deleted fact. An identifier stays in ident_common
// after deletes bring it back under the cap, and term_df and the counts are not
// reduced when a fact is deleted: deletes are rare next to writes, and
// the reranker uses frequencies only as ratios to the count of facts, so
// a store keeps close enough statistics without re-reading deleted text.

// RankIndexWriteBudget bounds how long one write spends indexing the facts
// it added; what does not fit is left to the idle backfiller. 0 means no
// bound, for benchmarks that need every write indexed before they measure.
var RankIndexWriteBudget = 100 * time.Millisecond

// One indexing transaction reads between rankIndexMinBatch and
// rankIndexBatch facts. It holds the store's write lock, so under a budget
// a call starts with the smallest batch and sizes each next one from the
// time the last took per fact, to fit what is left of the budget; with no
// budget every batch is the largest.
const (
	rankIndexMinBatch = 16
	rankIndexBatch    = 500
)

// IdentRowCap is the most facts an identifier keeps rows for: one in more
// facts is common (ident_common) and links nothing. Link settings may not
// ask for identifiers in more facts than this.
const IdentRowCap = 64

// migrateRankIndex creates the ranking index tables (see above) and sets
// both cursors to the newest arrival, so facts already stored are left to
// the backfill. Idempotent; it must run after migrateFactArrivals.
func migrateRankIndex(db *sql.DB) error {
	need, err := rankIndexMissing(db)
	if err != nil || !need {
		return err
	}
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_idents (
				h   INTEGER NOT NULL,
				rid INTEGER NOT NULL,
				PRIMARY KEY (h, rid)
			) WITHOUT ROWID`,
			`CREATE TABLE IF NOT EXISTS ident_common (h INTEGER PRIMARY KEY)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_idents_rid ON fact_idents(rid)`,
			`CREATE TRIGGER IF NOT EXISTS fact_idents_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_idents WHERE rid = old.rowid;
			END`,
			`CREATE TABLE IF NOT EXISTS term_df (
				h  INTEGER PRIMARY KEY,
				df INTEGER NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS rank_index (
				name  TEXT PRIMARY KEY,
				value INTEGER NOT NULL
			)`,
			// Another process may have created the tables while this one
			// waited for the lock; OR IGNORE keeps its cursors.
			`INSERT OR IGNORE INTO rank_index(name, value)
				SELECT 'high', COALESCE(MAX(seq), 0) FROM fact_arrivals`,
			`INSERT OR IGNORE INTO rank_index(name, value)
				SELECT 'low', COALESCE(MAX(seq), 0) FROM fact_arrivals`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('docs', 0)`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('words', 0)`,
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate rank index: %w", err)
			}
		}
		return nil
	})
}

// rankIndexMissing reports whether any part of the ranking index is
// missing, reading only.
func rankIndexMissing(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type='table' AND name IN ('fact_idents', 'ident_common', 'term_df', 'rank_index')) OR
		(type='index' AND name='idx_fact_idents_rid') OR
		(type='trigger' AND name='fact_idents_ad')`,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("migrate rank index: probe: %w", err)
	}
	if n < 6 {
		return true, nil
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM rank_index WHERE name IN ('high', 'low', 'docs', 'words')`).Scan(&rows); err != nil {
		return false, fmt.Errorf("migrate rank index: probe: %w", err)
	}
	return rows < 4, nil
}

// IndexRanking indexes facts for ranking that are not indexed yet: new
// arrivals first, then the backlog of facts stored before the index
// existed, newest first. Under a budget (0 is no bound) it runs small
// batches and stops before one that is not expected to fit what is left,
// so a call overruns its budget by at most one batch of the smallest
// size; it reports whether facts are left. A read-only store, or one
// without the index, has nothing to do. shmem admin embed calls it with
// no bound; a long-running process leaves the backlog to its idle
// backfiller instead (StartRankBackfill).
func (s *FactStore) IndexRanking(budget time.Duration) (more bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.indexRankingLocked(budget, 0, false)
}

// indexRankingLocked indexes arrivals above the "high" cursor and then,
// unless arrivalsOnly, the backlog below "low", stopping after limit
// facts (0 is no limit) or when the budget is spent (see IndexRanking).
// It reports whether it stopped with facts possibly left.
func (s *FactStore) indexRankingLocked(budget time.Duration, limit int, arrivalsOnly bool) (bool, error) {
	if s.readOnly || s.noRankIndex {
		return false, nil
	}
	// A read-only probe first: with nothing to index, a call takes no
	// write lock and writes nothing, so it never invalidates another
	// process's cache of the store.
	high, low, err := s.rankPending()
	if err != nil {
		return false, fmt.Errorf("index facts for ranking: %w", err)
	}
	if arrivalsOnly {
		low = false
	}
	if !high && !low {
		return false, nil
	}
	var deadline time.Time
	size := rankIndexBatch
	if budget > 0 {
		deadline = time.Now().Add(budget)
		size = rankIndexMinBatch
	}
	done := 0
	for _, pass := range []struct{ newer, pending bool }{{true, high}, {false, low}} {
		if !pass.pending {
			continue
		}
		for {
			// The first batch that indexes facts always runs, so a call
			// makes progress however small its budget; after it, a batch
			// runs only if one of the smallest size is expected to fit.
			if done > 0 && (size < rankIndexMinBatch || (!deadline.IsZero() && time.Now().After(deadline))) {
				return true, nil
			}
			// At the limit, say whether facts are left: a write that
			// indexed exactly its own facts leaves none.
			if limit > 0 && done >= limit {
				if !pass.newer {
					return true, nil
				}
				h, _, err := s.rankPending()
				return h || low, err
			}
			size = max(size, rankIndexMinBatch)
			want := size
			if limit > 0 {
				want = min(want, limit-done)
			}
			start := time.Now()
			n, err := s.indexRankBatch(pass.newer, want, false)
			if err != nil {
				return false, err
			}
			done += n
			if n < want {
				break
			}
			if !deadline.IsZero() {
				perFact := time.Since(start) / time.Duration(n)
				left := time.Until(deadline)
				size = 0
				if left > 0 {
					size = min(rankIndexBatch, int(left/max(perFact, time.Microsecond)))
				}
			}
		}
	}
	return false, nil
}

// rankPending reports, reading only, whether arrivals above the "high"
// cursor and facts at or below the "low" one are waiting to be indexed.
func (s *FactStore) rankPending() (high, low bool, err error) {
	err = s.db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM fact_arrivals WHERE seq > (SELECT value FROM rank_index WHERE name = 'high')),
		(SELECT value FROM rank_index WHERE name = 'low') > 0`,
	).Scan(&high, &low)
	return high, low, err
}

// indexRankingAfterWrite indexes, within RankIndexWriteBudget, as many
// arrivals above the "high" cursor as the write added. Those are the
// write's own facts unless arrivals were already waiting (an import past
// its budget, an older binary's writes), in which case it indexes as many
// of those instead, oldest first: a write's cost stays proportional to
// its own size and never takes on the backlog. Anything left, like a
// failure, is left to the idle backfiller and does not fail the write.
func (s *FactStore) indexRankingAfterWrite(added int) {
	if added <= 0 {
		return
	}
	more, err := s.indexRankingLocked(RankIndexWriteBudget, added, true)
	if err != nil {
		warn.Warnf("store", "indexing new facts for ranking failed (left to the idle backfill): %v", err)
	}
	if more || err != nil {
		s.mu.act.wake()
	}
}

// indexRankBatch indexes the next batch of facts above the "high" cursor
// (newer) or at and below the "low" one, moves the cursor past them, and
// returns how many facts it read. With failFast it does not wait for
// another connection's write lock: it returns an error that isBusy
// recognizes at once (see tryImmediateTx).
func (s *FactStore) indexRankBatch(newer bool, limit int, failFast bool) (int, error) {
	var read int
	tx := withImmediateTx
	if failFast {
		tx = tryImmediateTx
	}
	err := tx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		cursor := "low"
		q := `SELECT a.seq, a.rid, f.content,
				IFNULL(CASE WHEN json_valid(f.metadata) THEN json_extract(f.metadata, '$.kind') END, '')
			FROM fact_arrivals a JOIN facts f ON f.rowid = a.rid
			WHERE a.seq <= ? ORDER BY a.seq DESC LIMIT ?`
		if newer {
			cursor = "high"
			q = `SELECT a.seq, a.rid, f.content,
				IFNULL(CASE WHEN json_valid(f.metadata) THEN json_extract(f.metadata, '$.kind') END, '')
			FROM fact_arrivals a JOIN facts f ON f.rowid = a.rid
			WHERE a.seq > ? ORDER BY a.seq LIMIT ?`
		}
		var at int64
		if err := c.QueryRowContext(ctx, `SELECT value FROM rank_index WHERE name = ?`, cursor).Scan(&at); err != nil {
			return fmt.Errorf("read %s cursor: %w", cursor, err)
		}
		if !newer && at <= 0 {
			return nil // backfill done
		}
		type row struct {
			seq, rid      int64
			content, kind string
		}
		rows, err := c.QueryContext(ctx, q, at, limit)
		if err != nil {
			return err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.seq, &r.rid, &r.content, &r.kind); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		read = len(batch)
		// The identifier and word keys are hashes, so a batch's inserts
		// land all over their tables: a larger page cache for the batch
		// saves rereading pages (about 15% at 50,000 facts). The pooled
		// connection gets SQLite's default back after.
		if read > 0 {
			if _, err := c.ExecContext(ctx, "PRAGMA cache_size = -65536"); err == nil {
				defer c.ExecContext(ctx, "PRAGMA cache_size = -2000")
			}
		}

		df := map[int64]int64{}
		var docs, words int64
		delIdents, err := c.PrepareContext(ctx, `DELETE FROM fact_idents WHERE rid = ?`)
		if err != nil {
			return err
		}
		defer delIdents.Close()
		idents := map[int64][]int64{}
		for _, r := range batch {
			// A rowid freed without the delete trigger (a REPLACE
			// conflict) may still hold the old fact's identifiers.
			if _, err := delIdents.ExecContext(ctx, r.rid); err != nil {
				return err
			}
			if r.kind == "share-event" {
				continue // bookkeeping, not a memory: never ranked
			}
			for _, k := range rankterms.IndexKeys(r.content) {
				h := rankterms.WordHash(k)
				idents[h] = append(idents[h], r.rid)
			}
			ws := rankterms.Words(r.content, rankterms.ScanChars)
			docs++
			words += int64(len(ws))
			seen := make(map[int64]bool, len(ws))
			for _, w := range ws {
				h := rankterms.WordHash(w)
				if !seen[h] {
					seen[h] = true
					df[h]++
				}
			}
		}
		if len(idents) > 0 {
			ix, err := newIdentWriter(ctx, c)
			if err != nil {
				return err
			}
			defer ix.close()
			// In key order, so the inserts walk the tree once.
			for _, h := range slices.Sorted(maps.Keys(idents)) {
				if err := ix.add(ctx, h, idents[h]); err != nil {
					return err
				}
			}
		}
		if len(df) > 0 {
			up, err := c.PrepareContext(ctx, `INSERT INTO term_df(h, df) VALUES (?, ?)
				ON CONFLICT(h) DO UPDATE SET df = df + excluded.df`)
			if err != nil {
				return err
			}
			defer up.Close()
			for _, h := range slices.Sorted(maps.Keys(df)) {
				if _, err := up.ExecContext(ctx, h, df[h]); err != nil {
					return err
				}
			}
		}
		if newer && read == 0 {
			return nil // nothing new: write nothing
		}
		next := int64(0) // the backfill reached the oldest fact
		switch {
		case newer:
			next = batch[len(batch)-1].seq
		case len(batch) == limit:
			next = batch[len(batch)-1].seq - 1
		}
		_, err = c.ExecContext(ctx, `UPDATE rank_index SET value = CASE name
				WHEN ? THEN ?
				WHEN 'docs' THEN value + ?
				WHEN 'words' THEN value + ?
				ELSE value END`,
			cursor, next, docs, words)
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("index facts for ranking: %w", err)
	}
	return read, nil
}

// RankBacklog returns how many stored facts are not indexed for ranking
// yet; 0 on a store without the index.
func (s *FactStore) RankBacklog() (int, error) {
	if s.noRankIndex {
		return 0, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	err := s.db.QueryRow(`SELECT count(*) FROM fact_arrivals
		WHERE seq > (SELECT value FROM rank_index WHERE name = 'high')
		   OR seq <= (SELECT value FROM rank_index WHERE name = 'low')`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("rank backlog: %w", err)
	}
	return n, nil
}

// identWriter adds fact_idents rows, moving an identifier to
// ident_common once it is in more than IdentRowCap facts.
type identWriter struct {
	common, add1, count, promote, drop *sql.Stmt
}

func newIdentWriter(ctx context.Context, c *sql.Conn) (*identWriter, error) {
	w := &identWriter{}
	for _, p := range []struct {
		st *(*sql.Stmt)
		q  string
	}{
		{&w.common, `SELECT 1 FROM ident_common WHERE h = ?`},
		{&w.add1, `INSERT OR IGNORE INTO fact_idents(h, rid) VALUES (?, ?)`},
		{&w.count, `SELECT count(*) FROM (SELECT 1 FROM fact_idents WHERE h = ? LIMIT ?)`},
		{&w.promote, `INSERT OR IGNORE INTO ident_common(h) VALUES (?)`},
		{&w.drop, `DELETE FROM fact_idents WHERE h = ?`},
	} {
		st, err := c.PrepareContext(ctx, p.q)
		if err != nil {
			w.close()
			return nil, err
		}
		*p.st = st
	}
	return w, nil
}

func (w *identWriter) close() {
	for _, st := range []*sql.Stmt{w.common, w.add1, w.count, w.promote, w.drop} {
		if st != nil {
			st.Close()
		}
	}
}

// add records that facts rids have identifier h, unless h is common.
func (w *identWriter) add(ctx context.Context, h int64, rids []int64) error {
	var one int
	switch err := w.common.QueryRowContext(ctx, h).Scan(&one); err {
	case nil:
		return nil
	case sql.ErrNoRows:
	default:
		return err
	}
	for _, rid := range rids {
		if _, err := w.add1.ExecContext(ctx, h, rid); err != nil {
			return err
		}
	}
	var n int
	if err := w.count.QueryRowContext(ctx, h, IdentRowCap+1).Scan(&n); err != nil {
		return err
	}
	if n <= IdentRowCap {
		return nil
	}
	if _, err := w.promote.ExecContext(ctx, h); err != nil {
		return err
	}
	_, err := w.drop.ExecContext(ctx, h)
	return err
}

// IdentFacts returns up to limit facts that have the identifier key ident
// (see rankterms.IndexKeys), in rowid order, or common when it is in more
// than IdentRowCap facts. Nil on a store without the index.
func (s *FactStore) IdentFacts(ident string, limit int) (ids []types.FactID, common bool, err error) {
	if s.noRankIndex || ident == "" || limit <= 0 {
		return nil, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := rankterms.WordHash(ident)
	var one int
	switch err := s.db.QueryRow(`SELECT 1 FROM ident_common WHERE h = ?`, h).Scan(&one); err {
	case nil:
		return nil, true, nil
	case sql.ErrNoRows:
	default:
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	rows, err := s.db.Query(`SELECT f.id FROM (
			SELECT rid FROM fact_idents WHERE h = ? ORDER BY rid LIMIT ?
		) i JOIN facts f ON f.rowid = i.rid`, h, limit)
	if err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, false, rows.Err()
}

// TermStats is what the stored word statistics say about some words.
type TermStats struct {
	// Docs is how many facts were counted, and AvgWords their average
	// length in words (of their first rankterms.ScanChars bytes).
	Docs     int64
	AvgWords float64
	// DF is how many of those facts each word appears in.
	DF map[string]int64
}

// TermStats reads the stored document frequencies of words. A store
// without them (an older store opened read-only) answers zero counts.
func (s *FactStore) TermStats(words []string) (TermStats, error) {
	st := TermStats{DF: make(map[string]int64, len(words))}
	if s.noRankIndex {
		return st, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var total int64
	if err := s.db.QueryRow(`SELECT
			(SELECT value FROM rank_index WHERE name = 'docs'),
			(SELECT value FROM rank_index WHERE name = 'words')`).Scan(&st.Docs, &total); err != nil {
		return st, fmt.Errorf("term stats: %w", err)
	}
	if st.Docs > 0 {
		st.AvgWords = float64(total) / float64(st.Docs)
	}
	if len(words) == 0 {
		return st, nil
	}
	stmt, err := s.db.Prepare(`SELECT df FROM term_df WHERE h = ?`)
	if err != nil {
		return st, fmt.Errorf("term stats: %w", err)
	}
	defer stmt.Close()
	for _, w := range words {
		var df int64
		if err := stmt.QueryRow(rankterms.WordHash(w)).Scan(&df); err != nil && err != sql.ErrNoRows {
			return st, fmt.Errorf("term stats: %w", err)
		}
		st.DF[w] = df
	}
	return st, nil
}
