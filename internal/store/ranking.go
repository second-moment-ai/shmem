package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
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
//   - fact_ident_keys: one row per fact, keyed by its rowid, listing the
//     identifier hashes it was given fact_idents rows for, so a deleted
//     fact's rows can be found without a second index on fact_idents;
//   - term_df: how many facts each word appears in (by rankterms.WordHash,
//     over the first rankterms.ScanChars bytes of each fact), with the
//     number of facts counted and their total words in rank_index, for
//     the reranker's BM25;
//   - ident_pending and term_df_pending: the identifiers (one row per
//     fact) and word counts (one row per batch) of facts indexed by a
//     small batch, a write's own facts, but not yet added to fact_idents
//     and term_df. A fact's identifiers and words hash to rows all over
//     those tables, so adding them one fact at a time rewrites a page per
//     key; appended here, they cost a page or two, and are moved in many
//     facts at a time (mergePending). Readers add the pending part
//     (IdentFacts through an in-memory copy of ident_pending, TermStats
//     by reading term_df_pending), so what they see is exactly what they
//     would see had every write gone straight to the main tables.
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
// idle backfiller of a long-running process works through it, and merges
// term_df_pending, while nothing else uses the store (rank_backfill.go),
// and shmem admin index-build does it all at once (BuildRankIndex), in
// the window an upgrade offers. A user who puts that build off defers the
// old facts (below "low") to it; new arrivals are indexed as before.
//
// Deleting a fact queues its rowid in fact_idents_gone, by trigger (a
// trigger cannot decode the key list), and the next indexing transaction
// removes its rows and any pending identifiers; until then IdentFacts skips queued rowids, so links
// never lead to a deleted fact or to a new one that reused its rowid. An
// identifier stays in ident_common after deletes bring it back under the
// cap, and term_df and the counts are not reduced when a fact is deleted:
// deletes are rare next to writes, and the reranker uses frequencies only
// as ratios to the count of facts, so a store keeps close enough
// statistics without re-reading deleted text.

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

// A batch of at least rankDirectDF facts adds its identifiers and word
// counts straight to fact_idents and term_df, taking what is pending with
// it: so many keys land on most pages anyway. A smaller one (a write's
// own facts) appends them to ident_pending and term_df_pending. The
// backfiller merges those once they hold rankPendingMerge facts, or
// sooner when the store is idle; a write in a process without one asks
// for a detached drain at rankPendingMerge (see SetRankBackfillSpawner).
// Past rankPendingMax (no backfiller has kept up, or none runs) the
// write that finds it so merges the oldest
// rankPendingChunk pending facts: one write in that many pays for them
// all, at a little less than they would have cost one at a time. Readers
// read all that is pending, so these bound what an ask reads.
const (
	rankDirectDF     = 64
	rankPendingMerge = 256
	rankPendingMax   = 1024
	rankPendingChunk = 32
)

// rankGoneBatch is the most queued deletes one indexing transaction
// clears.
const rankGoneBatch = 256

// IdentRowCap is the most facts an identifier keeps rows for: one in more
// facts is common (ident_common) and links nothing. Link settings may not
// ask for identifiers in more facts than this.
const IdentRowCap = 64

// rankIndexTables are the ranking index's tables, and rankIndexTrigger
// its delete trigger.
var rankIndexTables = []string{
	"fact_idents", "ident_common", "fact_ident_keys", "fact_idents_gone",
	"ident_pending", "term_df", "term_df_pending", "rank_index",
}

const rankIndexTrigger = "fact_idents_gone_ad"

// rankIndexRows are rank_index's rows: the two cursors, the facts counted
// and their words, the facts in term_df_pending, and a number bumped at
// each change to ident_pending (identOverlay).
var rankIndexRows = []string{"high", "low", "docs", "words", "pending", "ident_ver"}

// migrateRankIndex creates the ranking index tables (see above) and sets
// both cursors to the newest arrival, so facts already stored are left to
// the backfill. A store with the first layout of the index (fact_idents
// with a second index on rowid, and no key lists) has it dropped and
// rebuilt: without key lists its rows could not be removed when facts are
// deleted. Dropping is quick (well under a second for a million facts);
// the rebuild is the backfill's. Idempotent; it must run after
// migrateFactArrivals.
func migrateRankIndex(db *sql.DB) error {
	need, err := rankIndexMissing(db)
	if err != nil || !need {
		return err
	}
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var legacy int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_fact_idents_rid'`).Scan(&legacy); err != nil {
			return fmt.Errorf("migrate rank index: %w", err)
		}
		var stmts []string
		if legacy > 0 {
			stmts = append(stmts, `DROP TRIGGER IF EXISTS fact_idents_ad`)
			for _, t := range rankIndexTables {
				stmts = append(stmts, `DROP TABLE IF EXISTS `+t)
			}
		}
		stmts = append(stmts,
			`CREATE TABLE IF NOT EXISTS fact_idents (
				h   INTEGER NOT NULL,
				rid INTEGER NOT NULL,
				PRIMARY KEY (h, rid)
			) WITHOUT ROWID`,
			`CREATE TABLE IF NOT EXISTS ident_common (h INTEGER PRIMARY KEY)`,
			// hs: the identifier hashes, 8 bytes each, little-endian.
			`CREATE TABLE IF NOT EXISTS fact_ident_keys (
				rid INTEGER PRIMARY KEY,
				hs  BLOB NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS fact_idents_gone (rid INTEGER PRIMARY KEY)`,
			// hs: every identifier hash of the fact, 8 bytes each,
			// little-endian.
			`CREATE TABLE IF NOT EXISTS ident_pending (
				rid INTEGER PRIMARY KEY,
				hs  BLOB NOT NULL
			)`,
			`CREATE TRIGGER IF NOT EXISTS `+rankIndexTrigger+` AFTER DELETE ON facts
			WHEN EXISTS (SELECT 1 FROM fact_ident_keys WHERE rid = old.rowid)
			  OR EXISTS (SELECT 1 FROM ident_pending WHERE rid = old.rowid) BEGIN
				INSERT OR IGNORE INTO fact_idents_gone(rid) VALUES (old.rowid);
			END`,
			`CREATE TABLE IF NOT EXISTS term_df (
				h  INTEGER PRIMARY KEY,
				df INTEGER NOT NULL
			)`,
			// n: the facts the row counts; hs: each one's distinct word
			// hashes, 8 bytes each, little-endian, so a hash's count is
			// how often it occurs.
			`CREATE TABLE IF NOT EXISTS term_df_pending (
				id INTEGER PRIMARY KEY,
				n  INTEGER NOT NULL,
				hs BLOB NOT NULL
			)`,
			`CREATE TABLE IF NOT EXISTS rank_index (
				name  TEXT PRIMARY KEY,
				value INTEGER NOT NULL
			)`,
			// Another process may have created the tables while this one
			// waited for the lock; OR IGNORE keeps its cursors.
			`INSERT OR IGNORE INTO rank_index(name, value)
				SELECT 'high', COALESCE(MAX(seq), 0) FROM fact_arrivals`,
			// A store this large that predates the index (no "low" yet)
			// gets its old facts deferred to the build: the upgrade that
			// brought this binary may have been run by an older one,
			// which offers no build, and the background paths would
			// otherwise index them in small batches, at many times the
			// writes. The hooks remind the user to run the build. Not
			// in an unattended process (SetRankUnattended), where no one
			// would.
			fmt.Sprintf(`INSERT OR IGNORE INTO rank_index(name, value)
				SELECT '%s', CAST(strftime('%%s', 'now') AS INTEGER)
				WHERE NOT EXISTS (SELECT 1 FROM rank_index WHERE name = 'low')
				  AND (SELECT count(*) FROM fact_arrivals) >= %d
				  AND %d = 0`, rankDeferredRow, RankAutoDeferMin, b2i(rankUnattended.Load())),
			`INSERT OR IGNORE INTO rank_index(name, value)
				SELECT 'low', COALESCE(MAX(seq), 0) FROM fact_arrivals`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('docs', 0)`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('words', 0)`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('pending', 0)`,
			`INSERT OR IGNORE INTO rank_index(name, value) VALUES ('ident_ver', 0)`,
		)
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate rank index: %w", err)
			}
		}
		return nil
	})
}

// rankIndexMissing reports whether any part of the ranking index is
// missing, or it has the first layout (see migrateRankIndex), reading
// only.
func rankIndexMissing(db *sql.DB) (bool, error) {
	var tables, trigger, legacy int
	q := `SELECT
		(SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN (` + placeholders(len(rankIndexTables)) + `)),
		(SELECT count(*) FROM sqlite_master WHERE type='trigger' AND name=?),
		(SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_fact_idents_rid')`
	args := make([]any, 0, len(rankIndexTables)+1)
	for _, t := range rankIndexTables {
		args = append(args, t)
	}
	args = append(args, rankIndexTrigger)
	if err := db.QueryRow(q, args...).Scan(&tables, &trigger, &legacy); err != nil {
		return false, fmt.Errorf("migrate rank index: probe: %w", err)
	}
	if tables < len(rankIndexTables) || trigger < 1 || legacy > 0 {
		return true, nil
	}
	var rows int
	if err := db.QueryRow(`SELECT count(*) FROM rank_index WHERE name IN (`+placeholders(len(rankIndexRows))+`)`,
		anySlice(rankIndexRows)...).Scan(&rows); err != nil {
		return false, fmt.Errorf("migrate rank index: probe: %w", err)
	}
	return rows < len(rankIndexRows), nil
}

func anySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}

// IndexRanking indexes facts for ranking that are not indexed yet: new
// arrivals first, then the backlog of facts stored before the index
// existed, newest first. Under a budget (0 is no bound) it runs small
// batches and stops before one that is not expected to fit what is left,
// so a call overruns its budget by at most one batch of the smallest
// size; it reports whether facts are left. With no bound it also merges
// term_df_pending and clears queued deletes. A read-only store, or one
// without the index, has nothing to do. Facts whose build was deferred
// (SetRankBuildDeferred) are left to the build (BuildRankIndex), which
// shmem admin index-build and shmem admin embed run.
func (s *FactStore) IndexRanking(budget time.Duration) (more bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	more, err = s.indexRankingLocked(budget, 0, false)
	if err != nil || budget > 0 || s.readOnly || s.noRankIndex {
		return more, err
	}
	for {
		w, err := s.rankChores()
		if err != nil {
			return false, fmt.Errorf("index facts for ranking: %w", err)
		}
		if w.pending == 0 && !w.gone {
			return more, nil
		}
		if err := s.rankChoreStep(false, rankPendingMax); err != nil {
			return false, err
		}
	}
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
	high, low, err := s.rankPending(false)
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
				h, _, err := s.rankPending(false)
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
// While the build is deferred (see SetRankBuildDeferred), or nothing in
// this process would read the index (SetRankIndexWanted), low is false:
// those facts wait for the build, so neither writes, the idle backfill
// nor a detached drain index them. While it is deferred, the background
// paths (background) also see no arrivals: a backlog of them (a large
// import past its writes' budgets) waits for the build too, rather than
// being indexed in small batches. Each write still indexes as many
// arrivals as it added.
func (s *FactStore) rankPending(background bool) (high, low bool, err error) {
	var deferred bool
	err = s.db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM fact_arrivals WHERE seq > (SELECT value FROM rank_index WHERE name = 'high')),
		(SELECT value FROM rank_index WHERE name = 'low') > 0,
		EXISTS (SELECT 1 FROM rank_index WHERE name = '`+rankDeferredRow+`' AND value > 0)`,
	).Scan(&high, &low, &deferred)
	if rankUnattended.Load() {
		deferred = false
	}
	if deferred || !rankIndexWanted() {
		low = false
	}
	if deferred && background {
		high = false
	}
	return high, low, err
}

// rankUnattended: see SetRankUnattended.
var rankUnattended atomic.Bool

// SetRankUnattended marks this process as one in which no user runs the
// index build (BuildRankIndex): a server holding other people's stores.
// Its migrations don't defer a large store's build, and its background
// paths ignore a deferral already recorded (by a CLI that opened the same
// store) and index the old facts themselves, in idle batches.
func SetRankUnattended(on bool) { rankUnattended.Store(on) }

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// rankIndexWantedFn, when set, reports whether anything reads the
// ranking index, so the old facts are worth indexing in the background.
var (
	rankIndexWantedMu sync.Mutex
	rankIndexWantedFn func() bool
)

// SetRankIndexWanted registers f, asked each time the background paths
// (a write, the idle backfill, a detached drain) look for old facts to
// index: when it says false they leave them, as for a deferred build, and
// index only new arrivals. It is asked every time, not remembered, so a
// setting that turns the readers back on takes effect at once. The QA
// package, which holds the readers' settings, registers it; with none
// registered the old facts are always indexed. BuildRankIndex ignores it.
func SetRankIndexWanted(f func() bool) {
	rankIndexWantedMu.Lock()
	rankIndexWantedFn = f
	rankIndexWantedMu.Unlock()
}

func rankIndexWanted() bool {
	rankIndexWantedMu.Lock()
	f := rankIndexWantedFn
	rankIndexWantedMu.Unlock()
	return f == nil || f()
}

// rankWork is the upkeep the index has waiting besides facts to index:
// facts in term_df_pending, and queued deletes.
type rankWork struct {
	pending int64
	gone    bool
}

// rankChores reads, reading only, the upkeep waiting (see rankWork).
func (s *FactStore) rankChores() (rankWork, error) {
	var w rankWork
	err := s.db.QueryRow(`SELECT
		(SELECT value FROM rank_index WHERE name = 'pending'),
		EXISTS (SELECT 1 FROM fact_idents_gone)`).Scan(&w.pending, &w.gone)
	return w, err
}

// rankChoreStep, in one transaction, clears up to rankGoneBatch queued
// deletes and merges up to limit pending facts. With failFast it does not
// wait for another connection's write lock (see tryImmediateTx).
func (s *FactStore) rankChoreStep(failFast bool, limit int64) error {
	tx := withImmediateTx
	if failFast {
		tx = tryImmediateTx
	}
	err := tx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		if err := clearGoneIdents(ctx, c); err != nil {
			return err
		}
		return applyPending(ctx, c, nil, nil, limit)
	})
	if err != nil {
		return fmt.Errorf("ranking index upkeep: %w", err)
	}
	return nil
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
	s.requestBackfill()
}

// indexRankBatch indexes the next batch of facts above the "high" cursor
// (newer) or at and below the "low" one, moves the cursor past them, and
// returns how many facts it read. It first clears queued deletes. With
// failFast it does not wait for another connection's write lock: it
// returns an error that isBusy recognizes at once (see tryImmediateTx).
func (s *FactStore) indexRankBatch(newer bool, limit int, failFast bool) (int, error) {
	var read int
	tx := withImmediateTx
	if failFast {
		tx = tryImmediateTx
	}
	err := tx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		if err := clearGoneIdents(ctx, c); err != nil {
			return err
		}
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
		if newer && read == 0 {
			return nil // nothing new: write nothing
		}
		direct := read >= rankDirectDF
		// The identifier and word keys are hashes, so a large batch's
		// inserts land all over their tables: a larger page cache for the
		// batch saves rereading pages (about 15% at 50,000 facts). The
		// pooled connection gets SQLite's default back after.
		if direct {
			if _, err := c.ExecContext(ctx, "PRAGMA cache_size = -65536"); err == nil {
				defer c.ExecContext(ctx, "PRAGMA cache_size = -2000")
			}
		}

		var docs, words int64
		idents := map[int64][]int64{} // direct: hash → rids
		df := map[int64]int64{}       // direct: hash → facts
		var pendingHs []int64         // small: each fact's distinct words
		var addIdent *sql.Stmt
		if !direct {
			if addIdent, err = c.PrepareContext(ctx, `INSERT OR REPLACE INTO ident_pending(rid, hs) VALUES (?, ?)`); err != nil {
				return err
			}
			defer addIdent.Close()
		}
		identsPended := false
		for _, r := range batch {
			// A rowid freed without the delete trigger (a REPLACE
			// conflict) may still hold the old fact's identifiers.
			if err := clearFactIdents(ctx, c, r.rid); err != nil {
				return err
			}
			if r.kind == "share-event" {
				continue // bookkeeping, not a memory: never ranked
			}
			keys := rankterms.IndexKeys(r.content)
			if direct {
				for _, k := range keys {
					h := rankterms.WordHash(k)
					idents[h] = append(idents[h], r.rid)
				}
			} else if len(keys) > 0 {
				hs := make([]int64, 0, len(keys))
				seenK := make(map[int64]bool, len(keys))
				for _, k := range keys {
					if h := rankterms.WordHash(k); !seenK[h] {
						seenK[h] = true
						hs = append(hs, h)
					}
				}
				if _, err := addIdent.ExecContext(ctx, r.rid, packHashes(hs)); err != nil {
					return err
				}
				identsPended = true
			}
			ws := rankterms.Words(r.content, rankterms.ScanChars)
			docs++
			words += int64(len(ws))
			seen := make(map[int64]bool, len(ws))
			for _, w := range ws {
				h := rankterms.WordHash(w)
				if !seen[h] {
					seen[h] = true
					if direct {
						df[h]++
					} else {
						pendingHs = append(pendingHs, h)
					}
				}
			}
		}
		pendingDelta, verDelta := int64(0), int64(0)
		if identsPended {
			verDelta = 1
		}
		if direct {
			// Takes everything pending in with the batch's own keys.
			if err := applyPending(ctx, c, idents, df, 0); err != nil {
				return err
			}
		} else if docs > 0 {
			if _, err := c.ExecContext(ctx, `INSERT INTO term_df_pending(n, hs) VALUES (?, ?)`, docs, packHashes(pendingHs)); err != nil {
				return err
			}
			pendingDelta = docs
		}
		next := int64(0) // the backfill reached the oldest fact
		switch {
		case newer:
			next = batch[len(batch)-1].seq
		case len(batch) == limit:
			next = batch[len(batch)-1].seq - 1
		}
		if _, err := c.ExecContext(ctx, `UPDATE rank_index SET value = CASE name
				WHEN ? THEN ?
				WHEN 'docs' THEN value + ?
				WHEN 'words' THEN value + ?
				WHEN 'pending' THEN value + ?
				WHEN 'ident_ver' THEN value + ?
				ELSE value END`,
			cursor, next, docs, words, pendingDelta, verDelta); err != nil {
			return err
		}
		// No backfiller keeps up (none may run): merge the oldest
		// rankPendingChunk pending facts, so readers' cost stays bounded.
		if pendingDelta > 0 {
			var pending int64
			if err := c.QueryRowContext(ctx, `SELECT value FROM rank_index WHERE name = 'pending'`).Scan(&pending); err != nil {
				return err
			}
			if pending > rankPendingMax {
				return applyPending(ctx, c, nil, nil, rankPendingChunk)
			}
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("index facts for ranking: %w", err)
	}
	return read, nil
}

// applyPending adds idents (hash → rowids) and df (hash → facts), and up
// to maxFacts of the oldest pending facts (0 is all of them), to
// fact_idents and term_df, in key order, and removes what it took from
// ident_pending and term_df_pending.
func applyPending(ctx context.Context, c *sql.Conn, idents map[int64][]int64, df map[int64]int64, maxFacts int64) error {
	if idents == nil {
		idents = map[int64][]int64{}
	}
	if df == nil {
		df = map[int64]int64{}
	}
	// Word counts, a batch row at a time, oldest first.
	rows, err := c.QueryContext(ctx, `SELECT id, n, hs FROM term_df_pending ORDER BY id`)
	if err != nil {
		return err
	}
	var lastID, facts int64
	for rows.Next() {
		var id, n int64
		var hs []byte
		if err := rows.Scan(&id, &n, &hs); err != nil {
			rows.Close()
			return err
		}
		for i := 0; i+8 <= len(hs); i += 8 {
			df[int64(binary.LittleEndian.Uint64(hs[i:]))]++
		}
		lastID = id
		facts += n
		if maxFacts > 0 && facts >= maxFacts {
			break
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	// Identifiers, a fact at a time, oldest first.
	q := `SELECT rid, hs FROM ident_pending ORDER BY rid`
	if maxFacts > 0 {
		q += fmt.Sprintf(` LIMIT %d`, maxFacts)
	}
	rows, err = c.QueryContext(ctx, q)
	if err != nil {
		return err
	}
	lastRid, pendedIdents := int64(0), false
	for rows.Next() {
		var rid int64
		var hs []byte
		if err := rows.Scan(&rid, &hs); err != nil {
			rows.Close()
			return err
		}
		for _, h := range unpackHashes(hs) {
			idents[h] = append(idents[h], rid)
		}
		lastRid, pendedIdents = rid, true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(idents) > 0 {
		ix, err := newIdentWriter(ctx, c)
		if err != nil {
			return err
		}
		defer ix.close()
		kept := map[int64][]int64{} // rid → hashes given rows
		// In key order, so the inserts walk the tree once.
		for _, h := range slices.Sorted(maps.Keys(idents)) {
			added, err := ix.add(ctx, h, idents[h])
			if err != nil {
				return err
			}
			if added {
				for _, rid := range idents[h] {
					if l := kept[rid]; len(l) == 0 || l[len(l)-1] != h {
						kept[rid] = append(l, h)
					}
				}
			}
		}
		if err := ix.writeKeys(ctx, kept); err != nil {
			return err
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
	if pendedIdents {
		if _, err := c.ExecContext(ctx, `DELETE FROM ident_pending WHERE rid <= ?`, lastRid); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `UPDATE rank_index SET value = value + 1 WHERE name = 'ident_ver'`); err != nil {
			return err
		}
	}
	if facts > 0 {
		if _, err := c.ExecContext(ctx, `DELETE FROM term_df_pending WHERE id <= ?`, lastID); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `UPDATE rank_index SET value = value - ? WHERE name = 'pending'`, facts); err != nil {
			return err
		}
	}
	return nil
}

// clearFactIdents removes the identifier rows of whatever fact last had
// rowid rid, by its key list, the list, and its pending identifiers.
func clearFactIdents(ctx context.Context, c *sql.Conn, rid int64) error {
	if res, err := c.ExecContext(ctx, `DELETE FROM ident_pending WHERE rid = ?`, rid); err != nil {
		return err
	} else if n, _ := res.RowsAffected(); n > 0 {
		if _, err := c.ExecContext(ctx, `UPDATE rank_index SET value = value + 1 WHERE name = 'ident_ver'`); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `DELETE FROM fact_idents_gone WHERE rid = ?`, rid); err != nil {
			return err
		}
	}
	var hs []byte
	switch err := c.QueryRowContext(ctx, `SELECT hs FROM fact_ident_keys WHERE rid = ?`, rid).Scan(&hs); err {
	case nil:
	case sql.ErrNoRows:
		// Nothing left to remove, but the queue entry must still go: a
		// fact merged without kept identifiers has no key list, and a
		// stale entry would hide a new fact that reuses the rowid.
		_, err := c.ExecContext(ctx, `DELETE FROM fact_idents_gone WHERE rid = ?`, rid)
		return err
	default:
		return err
	}
	for _, h := range unpackHashes(hs) {
		if _, err := c.ExecContext(ctx, `DELETE FROM fact_idents WHERE h = ? AND rid = ?`, h, rid); err != nil {
			return err
		}
	}
	if _, err := c.ExecContext(ctx, `DELETE FROM fact_ident_keys WHERE rid = ?`, rid); err != nil {
		return err
	}
	_, err := c.ExecContext(ctx, `DELETE FROM fact_idents_gone WHERE rid = ?`, rid)
	return err
}

// clearGoneIdents removes the identifier rows of up to rankGoneBatch
// deleted facts queued in fact_idents_gone.
func clearGoneIdents(ctx context.Context, c *sql.Conn) error {
	rows, err := c.QueryContext(ctx, `SELECT rid FROM fact_idents_gone LIMIT ?`, rankGoneBatch)
	if err != nil {
		return err
	}
	var rids []int64
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			rows.Close()
			return err
		}
		rids = append(rids, rid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, rid := range rids {
		if err := clearFactIdents(ctx, c, rid); err != nil {
			return err
		}
	}
	return nil
}

func packHashes(hs []int64) []byte {
	b := make([]byte, 8*len(hs))
	for i, h := range hs {
		binary.LittleEndian.PutUint64(b[8*i:], uint64(h))
	}
	return b
}

func unpackHashes(b []byte) []int64 {
	hs := make([]int64, len(b)/8)
	for i := range hs {
		hs[i] = int64(binary.LittleEndian.Uint64(b[8*i:]))
	}
	return hs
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
// ident_common once it is in more than IdentRowCap facts, and writes the
// facts' key lists.
type identWriter struct {
	common, add1, count, promote, drop, keys *sql.Stmt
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
		{&w.keys, `INSERT OR REPLACE INTO fact_ident_keys(rid, hs) VALUES (?, ?)`},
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
	for _, st := range []*sql.Stmt{w.common, w.add1, w.count, w.promote, w.drop, w.keys} {
		if st != nil {
			st.Close()
		}
	}
}

// add records that facts rids have identifier h, unless h is common, and
// reports whether it added rows. A row added and then dropped because h
// became common still counts: the key lists may name a hash with no rows.
func (w *identWriter) add(ctx context.Context, h int64, rids []int64) (bool, error) {
	var one int
	switch err := w.common.QueryRowContext(ctx, h).Scan(&one); err {
	case nil:
		return false, nil
	case sql.ErrNoRows:
	default:
		return false, err
	}
	for _, rid := range rids {
		if _, err := w.add1.ExecContext(ctx, h, rid); err != nil {
			return false, err
		}
	}
	var n int
	if err := w.count.QueryRowContext(ctx, h, IdentRowCap+1).Scan(&n); err != nil {
		return false, err
	}
	if n <= IdentRowCap {
		return true, nil
	}
	if _, err := w.promote.ExecContext(ctx, h); err != nil {
		return false, err
	}
	_, err := w.drop.ExecContext(ctx, h)
	return false, err
}

// writeKeys stores each fact's key list: the hashes it was given rows
// for, in rowid order so the inserts walk the table once.
func (w *identWriter) writeKeys(ctx context.Context, kept map[int64][]int64) error {
	for _, rid := range slices.Sorted(maps.Keys(kept)) {
		if _, err := w.keys.ExecContext(ctx, rid, packHashes(kept[rid])); err != nil {
			return err
		}
	}
	return nil
}

// identOverlay is an in-memory copy of ident_pending, hash → rowids,
// reloaded when rank_index's ident_ver says it changed.
type identOverlay struct {
	mu     sync.Mutex
	loaded bool
	ver    int64
	m      map[int64][]int64
}

// pendingRids returns the rowids of pending facts with identifier hash h,
// as of ident_ver ver, reloading the copy when it is stale.
func (o *identOverlay) pendingRids(db interface {
	Query(string, ...any) (*sql.Rows, error)
}, ver, h int64) ([]int64, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.loaded || o.ver != ver {
		m := map[int64][]int64{}
		rows, err := db.Query(`SELECT rid, hs FROM ident_pending`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var rid int64
			var hs []byte
			if err := rows.Scan(&rid, &hs); err != nil {
				rows.Close()
				return nil, err
			}
			for _, k := range unpackHashes(hs) {
				m[k] = append(m[k], rid)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		o.m, o.ver, o.loaded = m, ver, true
	}
	return o.m[h], nil
}

// IdentFacts returns up to limit facts that have the identifier key ident
// (see rankterms.IndexKeys), in rowid order, or common when it is in more
// than IdentRowCap facts. Pending identifiers count as rows would: an
// identifier whose rows and pending facts together pass IdentRowCap is
// common, as it would be once they are merged. Nil on a store without
// the index.
func (s *FactStore) IdentFacts(ident string, limit int) (ids []types.FactID, common bool, err error) {
	if s.noRankIndex || ident == "" || limit <= 0 {
		return nil, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	h := rankterms.WordHash(ident)
	// One read transaction, so a merge committing mid-read is seen once
	// rather than counted twice toward IdentRowCap.
	tx, err := s.db.Begin()
	if err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	defer tx.Rollback()
	var isCommon, ver int64
	if err := tx.QueryRow(`SELECT EXISTS (SELECT 1 FROM ident_common WHERE h = ?),
		(SELECT value FROM rank_index WHERE name = 'ident_ver')`, h).Scan(&isCommon, &ver); err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	if isCommon != 0 {
		return nil, true, nil
	}
	pend, err := s.identOverlay.pendingRids(tx, ver, h)
	if err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	// Rows of a deleted fact are skipped until they are cleared: its
	// rowid may already belong to a new fact.
	rows, err := tx.Query(`SELECT rid FROM fact_idents WHERE h = ?
			AND rid NOT IN (SELECT rid FROM fact_idents_gone)
		ORDER BY rid LIMIT ?`, h, IdentRowCap+1)
	if err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	var rids []int64
	for rows.Next() {
		var rid int64
		if err := rows.Scan(&rid); err != nil {
			rows.Close()
			return nil, false, err
		}
		rids = append(rids, rid)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(pend) > 0 {
		gone := map[int64]bool{}
		grows, err := tx.Query(`SELECT rid FROM fact_idents_gone`)
		if err != nil {
			return nil, false, fmt.Errorf("ident facts: %w", err)
		}
		for grows.Next() {
			var rid int64
			if err := grows.Scan(&rid); err != nil {
				grows.Close()
				return nil, false, err
			}
			gone[rid] = true
		}
		grows.Close()
		for _, rid := range pend {
			if !gone[rid] {
				rids = append(rids, rid)
			}
		}
		if len(rids) > IdentRowCap {
			return nil, true, nil
		}
		slices.Sort(rids)
		rids = slices.Compact(rids)
	}
	if len(rids) > limit {
		rids = rids[:limit]
	}
	if len(rids) == 0 {
		return nil, false, nil
	}
	args := make([]any, len(rids))
	for i, r := range rids {
		args[i] = r
	}
	frows, err := tx.Query(`SELECT id FROM facts WHERE rowid IN (`+placeholders(len(rids))+`) ORDER BY rowid`, args...)
	if err != nil {
		return nil, false, fmt.Errorf("ident facts: %w", err)
	}
	defer frows.Close()
	for frows.Next() {
		var id string
		if err := frows.Scan(&id); err != nil {
			return nil, false, err
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, false, frows.Err()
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

// TermStats reads the stored document frequencies of words: term_df's
// counts plus term_df_pending's, read in one transaction so a concurrent
// merge is counted once. A store without them (an older store opened
// read-only) answers zero counts.
func (s *FactStore) TermStats(words []string) (TermStats, error) {
	st := TermStats{DF: make(map[string]int64, len(words))}
	if s.noRankIndex {
		return st, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	tx, err := s.db.Begin()
	if err != nil {
		return st, fmt.Errorf("term stats: %w", err)
	}
	defer tx.Rollback()
	var total, pending int64
	if err := tx.QueryRow(`SELECT
			(SELECT value FROM rank_index WHERE name = 'docs'),
			(SELECT value FROM rank_index WHERE name = 'words'),
			(SELECT value FROM rank_index WHERE name = 'pending')`).Scan(&st.Docs, &total, &pending); err != nil {
		return st, fmt.Errorf("term stats: %w", err)
	}
	if st.Docs > 0 {
		st.AvgWords = float64(total) / float64(st.Docs)
	}
	if len(words) == 0 {
		return st, nil
	}
	byHash := make(map[int64]string, len(words))
	for _, w := range words {
		byHash[rankterms.WordHash(w)] = w
		st.DF[w] = 0
	}
	if pending > 0 {
		rows, err := tx.Query(`SELECT hs FROM term_df_pending`)
		if err != nil {
			return st, fmt.Errorf("term stats: %w", err)
		}
		for rows.Next() {
			var hs []byte
			if err := rows.Scan(&hs); err != nil {
				rows.Close()
				return st, fmt.Errorf("term stats: %w", err)
			}
			for i := 0; i+8 <= len(hs); i += 8 {
				if w, ok := byHash[int64(binary.LittleEndian.Uint64(hs[i:]))]; ok {
					st.DF[w]++
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return st, fmt.Errorf("term stats: %w", err)
		}
	}
	stmt, err := tx.Prepare(`SELECT df FROM term_df WHERE h = ?`)
	if err != nil {
		return st, fmt.Errorf("term stats: %w", err)
	}
	defer stmt.Close()
	for h, w := range byHash {
		var df int64
		if err := stmt.QueryRow(h).Scan(&df); err != nil && err != sql.ErrNoRows {
			return st, fmt.Errorf("term stats: %w", err)
		}
		st.DF[w] += df
	}
	return st, nil
}
