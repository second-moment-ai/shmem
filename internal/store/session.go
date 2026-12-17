package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// migrateFactSession creates fact_session, an index from each fact that
// carries a session_id to its session and its place in the session's
// capture order: one row per such fact, keyed by the fact's rowid.
//
// Capture order is the fact's timestamp as UTC milliseconds, then its
// rowid. A session's facts are written on one machine, so that machine's
// clock orders them consistently. Facts that arrive interleaved (parallel
// subagents in one session) or out of order (pulled from another machine)
// still sort by when they were captured, not when this store received them,
// which is why fact_arrivals cannot serve here.
//
// Like fact_times it is a side table kept in step by triggers, so writes
// from older binaries that do not know it exists still fill it, and it
// needs no schema-version bump. A fact with no session_id, or with a
// timestamp SQLite can't parse, gets no row. Facts are immutable, but the
// update trigger keeps the row right if a timestamp or metadata is ever
// rewritten.
//
// Unlike fact_times, the backfill of facts already in the store cannot read
// an index: session_id lives in the metadata column, so it reads every row
// in full, and on a store of a million facts that takes seconds. Every other
// process waits for the write lock only busy_timeout, so one long backfill
// transaction would make concurrent hooks fail and lose their captures. So
// the table, its triggers and a resume point commit first, in one short
// transaction, and the backfill then runs in rowid batches (see
// backfillFactSession), each its own short transaction. From the first
// commit on, new writes are indexed by the triggers; until the backfill
// finishes, which may take several opens on a large store, Neighbors uses
// time for every fact, since a session's older facts may have no row yet.
func migrateFactSession(db *sql.DB, p *openPace) error {
	// Probe before taking any lock, so once the backfill is done every open
	// only reads here.
	schemaMissing, pending, err := factSessionState(db)
	if err != nil {
		return err
	}
	if !schemaMissing {
		if !pending {
			return nil
		}
		return backfillBestEffort(db, p)
	}
	if err := withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var existed int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_session'`,
		).Scan(&existed); err != nil {
			return fmt.Errorf("migrate fact_session: probe: %w", err)
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_session (
				rid     INTEGER PRIMARY KEY,
				session TEXT NOT NULL,
				ts_ms   INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_session_order ON fact_session(session, ts_ms, rid)`,
			// Recreated, not kept: a store whose schema was left incomplete
			// may carry triggers of an older shape, and they would survive
			// CREATE TRIGGER IF NOT EXISTS.
			`DROP TRIGGER IF EXISTS fact_session_ai`,
			`DROP TRIGGER IF EXISTS fact_session_ad`,
			`DROP TRIGGER IF EXISTS fact_session_au`,
			// Unconditional, unlike fact_times_ai: a REPLACE conflict on
			// facts frees a rowid without firing the delete trigger, and the
			// fact that reuses it may have no session, so any row left for
			// that rowid is cleared first.
			`CREATE TRIGGER fact_session_ai AFTER INSERT ON facts BEGIN
				DELETE FROM fact_session WHERE rid = new.rowid;
				INSERT INTO fact_session(rid, session, ts_ms) SELECT ` + fmt.Sprintf(sessionRow, "new") + `
					WHERE ` + fmt.Sprintf(sessionWhen, "new") + `;
			END`,
			`CREATE TRIGGER fact_session_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_session WHERE rid = old.rowid;
			END`,
			`CREATE TRIGGER fact_session_au AFTER UPDATE OF timestamp, metadata ON facts BEGIN
				DELETE FROM fact_session WHERE rid = old.rowid;
				INSERT INTO fact_session(rid, session, ts_ms) SELECT ` + fmt.Sprintf(sessionRow, "new") + `
					WHERE ` + fmt.Sprintf(sessionWhen, "new") + `;
			END`,
			// The backfill's resume point: the highest rowid it has
			// covered. A row here means the backfill is unfinished.
			`CREATE TABLE IF NOT EXISTS fact_session_backfill (done_rid INTEGER NOT NULL)`,
		}
		// Another process may have created the table while this one waited
		// for the lock; only the process that creates it schedules the
		// backfill, so it is scheduled exactly once.
		if existed == 0 {
			stmts = append(stmts, `INSERT INTO fact_session_backfill(done_rid) VALUES (0)`)
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate fact_session: %w", err)
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return backfillBestEffort(db, p)
}

// backfillBestEffort runs backfillFactSession and drops any error except a
// read-only one, which the caller needs in order to reopen the store
// read-only. The backfill is never worth failing an open over: until it
// finishes, Neighbors uses time, and the next open resumes it. A read that
// meets a long writer (a sync pull, an import) would otherwise fail at
// busy_timeout over work it does not need.
func backfillBestEffort(db *sql.DB, p *openPace) error {
	if err := backfillFactSession(db, p); err != nil && isReadOnlyErr(err) {
		return err
	}
	return nil
}

// The outer CASE keeps json_type and json_extract off metadata that is not
// valid JSON, where they would raise an error and abort the write that fired
// the trigger; AND does not promise to short-circuit. Only a string
// session_id counts, so a numeric 5 and the string "5" are not one session.
// %[1]s is the row's alias (new, or f).
const (
	sessionID = `(CASE WHEN json_valid(%[1]s.metadata) THEN
		CASE WHEN json_type(%[1]s.metadata, '$.session_id') = 'text'
			THEN json_extract(%[1]s.metadata, '$.session_id') END END)`
	sessionWhen = sessionID + ` <> '' AND unixepoch(%[1]s.timestamp) IS NOT NULL`
	sessionRow  = `%[1]s.rowid, ` + sessionID + `, CAST(round(unixepoch(%[1]s.timestamp, 'subsec') * 1000) AS INTEGER)`
)

// Backfill pacing. A batch reads every row in its rowid range in full,
// and how long a rowid takes varies tenfold with fact size and how much
// of the store is cached, so batches are sized by time, not count: each
// aims to take about factSessionMaxBatch (less within an open's budget,
// openBudget), from the time per rowid of the batch before, and covers at
// most factSessionBatch rowids. The first batch, with no time measured
// yet, covers factSessionFirst, small enough to take well under a second
// on a slow store. Between batches the backfill sleeps factSessionYield,
// longer than SQLite's busy handler sleeps between retries (at most
// 100 ms), so a process waiting for the lock gets it: batches run back to
// back would leave a gap of microseconds that a waiter almost never wakes
// into, and it would wait out the whole backfill and fail at
// busy_timeout. One open spends at most openBudget on this and every
// other paced step, and leaves the rest to the next, or to a detached
// drain a write requests (see rankBacklogged), so no single command, a
// hook included, stalls for long on a large store. The same pacing serves
// every side table derived from facts.metadata (fact_message too).
// Variables so tests can change them.
var (
	factSessionBatch    int64 = 20_000
	factSessionFirst    int64 = 2_000
	factSessionMaxBatch       = time.Second
	factSessionYield          = 150 * time.Millisecond
)

// factSessionPacer sizes one run's backfill batches from the time per
// rowid of the last one (see the pacing above). A batch grows to at most
// 4 times the last, so one that went fast over a sparse rowid range (many
// deletes) does not size the next to the count cap on a dense one.
type factSessionPacer struct {
	perRow time.Duration
	last   int64
}

// size is the rowid count of the next batch, aimed at taking about target.
func (p *factSessionPacer) size(target time.Duration) int64 {
	n := max(1, min(factSessionFirst, factSessionBatch))
	if p.perRow > 0 {
		n = max(1, min(factSessionBatch, 4*p.last, int64(target/p.perRow)))
	}
	return n
}

// record notes that a batch of n rowids took d.
func (p *factSessionPacer) record(n int64, d time.Duration) {
	p.perRow = max(d/time.Duration(n), time.Nanosecond)
	p.last = n
}

// step runs one batch of the first unfinished side-table backfill
// (metaBackfillStep) aimed at taking about target, and reports whether
// every backfill is done.
func (p *factSessionPacer) step(db *sql.DB, target time.Duration) (bool, error) {
	n := p.size(target)
	start := time.Now()
	done, err := metaBackfillStep(db, n)
	if err == nil {
		p.record(n, time.Since(start))
	}
	return done, err
}

// factSessionBatchHook, when set, runs inside each backfill batch's
// transaction with the batch's size in rowids, and an error from it fails
// the batch. Tests use it to make a batch hold the lock longer, or fail.
var factSessionBatchHook func(size int64) error

// backfillFactSession indexes the facts that were in the store before
// fact_session existed, batch by batch from the resume point in
// fact_session_backfill, within the open's budget (p), and deletes the
// resume point when it passes the last fact. Each batch reads and
// advances the resume point inside its own transaction, so a process that
// stops partway leaves a point the next open resumes from, and two
// processes opening the store at once take turns rather than repeat work.
// Rows the triggers already wrote are kept (INSERT OR IGNORE): they come
// from the same fact, and a fact deleted meanwhile has no row to backfill.
// A no-op when no backfill is pending.
func backfillFactSession(db *sql.DB, p *openPace) error {
	return pacedBackfill(db, p, "fact_session", "fact_session_backfill", execFill(factSessionInsert))
}

// pacedBackfill is the batch loop behind backfillFactSession, shared with
// the other side tables derived from facts.metadata (fact_message). It runs
// backfillBatchStep batch by batch, sized and spaced as described at
// factSessionBatch, within the open's budget p.
func pacedBackfill(db *sql.DB, p *openPace, table, resumeTable string, fill backfillFill) error {
	var sz factSessionPacer
	for {
		if !p.next(factSessionYield) {
			return nil
		}
		n := sz.size(min(factSessionMaxBatch, max(time.Until(p.deadline), time.Millisecond)))
		start := time.Now()
		done, err := backfillBatchStep(db, p, table, resumeTable, fill, n)
		if err != nil || done {
			return err
		}
		sz.record(n, time.Since(start))
	}
}

// backfillBatchStep runs one backfill batch of size rowids and reports
// whether the backfill is done. It reads the resume point from
// resumeTable (one done_rid row; none means done), runs fill over the
// batch's (from, to] rowid bounds, and advances or deletes the resume
// point, all in one immediate transaction. p, when not nil, is told about
// a batch that did no work.
func backfillBatchStep(db *sql.DB, p *openPace, table, resumeTable string, fill backfillFill, size int64) (done bool, err error) {
	err = withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var from int64
		err := c.QueryRowContext(ctx, `SELECT done_rid FROM `+resumeTable).Scan(&from)
		if err == sql.ErrNoRows {
			done = true
			p.light()
			return nil
		}
		if err != nil {
			return fmt.Errorf("backfill %s: %w", table, err)
		}
		to := from + size
		var has int
		if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM facts WHERE rowid > ? AND rowid <= ?)`, from, to).Scan(&has); err != nil {
			return fmt.Errorf("backfill %s: %w", table, err)
		}
		if has == 0 {
			p.light()
		}
		if factSessionBatchHook != nil {
			if err := factSessionBatchHook(size); err != nil {
				return err
			}
		}
		if err := fill(ctx, c, from, to); err != nil {
			return fmt.Errorf("backfill %s: %w", table, err)
		}
		var more int
		if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM facts WHERE rowid > ?)`, to).Scan(&more); err != nil {
			return fmt.Errorf("backfill %s: %w", table, err)
		}
		if more == 0 {
			done = true
			_, err = c.ExecContext(ctx, `DELETE FROM `+resumeTable)
		} else {
			_, err = c.ExecContext(ctx, `UPDATE `+resumeTable+` SET done_rid = ?`, to)
		}
		if err != nil {
			return fmt.Errorf("backfill %s: %w", table, err)
		}
		return nil
	})
	return done, err
}

// factSessionInsert fills fact_session for facts with rowid in (from, to].
var factSessionInsert = `INSERT OR IGNORE INTO fact_session(rid, session, ts_ms)
			SELECT ` + fmt.Sprintf(sessionRow, "f") + ` FROM facts f
			WHERE f.rowid > ? AND f.rowid <= ? AND ` + fmt.Sprintf(sessionWhen, "f")

// backfillFill does one backfill batch's work over facts with rowid in
// (from, to], on c, inside the batch's transaction.
type backfillFill func(ctx context.Context, c *sql.Conn, from, to int64) error

// execFill is a backfillFill that runs one statement taking the batch's
// from and to as its two arguments.
func execFill(stmt string) backfillFill {
	return func(ctx context.Context, c *sql.Conn, from, to int64) error {
		_, err := c.ExecContext(ctx, stmt, from, to)
		return err
	}
}

// metaBackfill is one backfill over facts that existed before a release
// added it, run in rowid batches (backfillBatchStep): a side table
// derived from facts.metadata, or a label put on facts (see
// backfillReadKind). It names what it fills, its resume table, and the
// fill that does a batch's (from, to] rowid range.
type metaBackfill struct {
	table, resumeTable string
	fill               backfillFill
}

// metaBackfills are the backfills FinishSessionBackfill finishes, in the
// order it runs them. fact_message's insert reads only facts, not
// fact_session, so the order is not a data dependency; it is the order
// each open keeps too (backfillFactMessageBestEffort waits for
// fact_session), so the finisher and the opens never work on both at
// once, and session neighbours, which every ask can use, come first.
var metaBackfills = []metaBackfill{
	{"fact_session", "fact_session_backfill", execFill(factSessionInsert)},
	{"fact_message", "fact_message_backfill", execFill(factMessageInsert)},
	{"read kind", readKindResumeTable, fillReadKind},
}

// backfillPending reports, reading only, whether resumeTable exists and
// holds a resume point, so its backfill is unfinished. A store whose
// migration has not created the table has nothing to resume.
func backfillPending(db *sql.DB, resumeTable string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name=?`, resumeTable).Scan(&n); err != nil {
		return false, fmt.Errorf("backfill %s: probe: %w", resumeTable, err)
	}
	if n == 0 {
		return false, nil
	}
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM ` + resumeTable + `)`).Scan(&n); err != nil {
		return false, fmt.Errorf("backfill %s: probe: %w", resumeTable, err)
	}
	return n == 1, nil
}

// metaBackfillStep runs one batch of size rowids of the first unfinished
// backfill in metaBackfills, outside any open's budget (the ranking-index
// build and FinishSessionBackfill drive it), and reports whether every
// backfill is done. One call runs at most one batch, so a batch's time
// stays what the caller sized it for.
func metaBackfillStep(db *sql.DB, size int64) (done bool, err error) {
	for i, b := range metaBackfills {
		pending, err := backfillPending(db, b.resumeTable)
		if err != nil {
			return false, err
		}
		if !pending {
			continue
		}
		done, err := backfillBatchStep(db, nil, b.table, b.resumeTable, b.fill, size)
		if err != nil || !done {
			return false, err
		}
		for _, later := range metaBackfills[i+1:] {
			if pending, err := backfillPending(db, later.resumeTable); err != nil || pending {
				return false, err
			}
		}
		return true, nil
	}
	return true, nil
}

// SessionBackfillLeft returns about how many facts the session-tracking
// backfills (metaBackfills: fact_session, then fact_message) have left to
// read, summed: each counts the rowids past its resume point, deleted
// facts' gaps included, so a store with both unfinished counts each fact
// twice, once per read. 0 once both are done, or on a store without
// fact_session.
func (s *FactStore) SessionBackfillLeft() (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.sessionBackfillLeftLocked()
}

// sessionBackfillLeftLocked is SessionBackfillLeft for a caller that
// holds s.mu.
func (s *FactStore) sessionBackfillLeftLocked() (int, error) {
	if s.noFactSession {
		return 0, nil
	}
	total := 0
	for _, b := range metaBackfills {
		pending, err := backfillPending(s.db, b.resumeTable)
		if err != nil {
			return 0, err
		}
		if !pending {
			continue
		}
		var left sql.NullInt64
		err = s.db.QueryRow(`SELECT (SELECT COALESCE(MAX(rowid), 0) FROM facts) - done_rid
			FROM ` + b.resumeTable).Scan(&left)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("session backfill left: %w", err)
		}
		total += int(max(left.Int64, 0))
	}
	return total, nil
}

// FinishSessionBackfill runs the session-tracking backfills
// (metaBackfills: fact_session, then fact_message) to the end in one
// call, rather than a batch per open, in batches of about maxBatch each
// (at most factSessionBatch rowids), pausing factSessionYield between
// them so other processes' writes get the write lock. It stops early,
// with the resume points kept, once ctx is done, and calls progress, if
// set, with SessionBackfillLeft after each batch. It reports whether
// both backfills are done.
func (s *FactStore) FinishSessionBackfill(ctx context.Context, maxBatch time.Duration, progress func(left int)) (bool, error) {
	if s.readOnly || s.noFactSession {
		return true, nil
	}
	var p factSessionPacer
	for first := true; ; first = false {
		if !first {
			if ctx.Err() != nil {
				return false, nil
			}
			time.Sleep(factSessionYield)
		}
		s.mu.Lock()
		done, err := p.step(s.db, maxBatch)
		s.mu.Unlock()
		if err != nil {
			return false, err
		}
		if progress != nil {
			left := 0
			if !done {
				if left, err = s.SessionBackfillLeft(); err != nil {
					return false, err
				}
			}
			progress(left)
		}
		if done {
			return true, nil
		}
	}
}

// factSessionState reports, reading only, whether the store lacks
// fact_session, its index, any of its triggers, or its resume table, and
// whether a backfill is still to finish.
func factSessionState(db *sql.DB) (schemaMissing, pending bool, err error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type='table' AND name IN ('fact_session', 'fact_session_backfill')) OR
		(type='index' AND name='idx_fact_session_order') OR
		(type='trigger' AND name IN ('fact_session_ai', 'fact_session_ad', 'fact_session_au'))`,
	).Scan(&n); err != nil {
		return false, false, fmt.Errorf("migrate fact_session: probe: %w", err)
	}
	if n < 6 {
		return true, false, nil
	}
	var p int
	if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_session_backfill)`).Scan(&p); err != nil {
		return false, false, fmt.Errorf("migrate fact_session: probe backfill: %w", err)
	}
	return false, p == 1, nil
}

// sessionNeighbors returns the facts around the fact at rid within its own
// session, in capture order: up to window before it, the fact itself, and
// up to window after. ok is false when the fact has no session row, so the
// caller falls back to time across the store. The caller holds s.mu.
func (s *FactStore) sessionNeighbors(rid int64, window int) (ids []types.FactID, ok bool, err error) {
	if s.noFactSession {
		return nil, false, nil
	}
	// Until the backfill finishes, a session's older facts may have no row,
	// and a same-session answer would silently leave them out.
	var pending int
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_session_backfill)`).Scan(&pending); err != nil {
		return nil, false, fmt.Errorf("session neighbors: %w", err)
	}
	if pending == 1 {
		return nil, false, nil
	}
	var session string
	var ts int64
	err = s.db.QueryRow(`SELECT session, ts_ms FROM fact_session WHERE rid = ?`, rid).Scan(&session, &ts)
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("session neighbors: %w", err)
	}
	rows, err := s.db.Query(`
		SELECT f.id FROM (
			SELECT * FROM (
				SELECT rid, ts_ms FROM fact_session WHERE session = ? AND (ts_ms, rid) < (?, ?)
				ORDER BY ts_ms DESC, rid DESC LIMIT ?)
			UNION ALL SELECT ?, ?
			UNION ALL SELECT * FROM (
				SELECT rid, ts_ms FROM fact_session WHERE session = ? AND (ts_ms, rid) > (?, ?)
				ORDER BY ts_ms, rid LIMIT ?)
		) t JOIN facts f ON f.rowid = t.rid
		ORDER BY t.ts_ms, t.rid`,
		session, ts, rid, window, rid, ts, session, ts, rid, window)
	if err != nil {
		return nil, false, fmt.Errorf("session neighbors: %w", err)
	}
	ids, err = scanIDs(rows)
	if err != nil {
		return nil, false, err
	}
	return ids, true, nil
}
