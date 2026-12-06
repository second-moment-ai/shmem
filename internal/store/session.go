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
func migrateFactSession(db *sql.DB) error {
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
		return backfillBestEffort(db)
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
	return backfillBestEffort(db)
}

// backfillBestEffort runs backfillFactSession and drops any error except a
// read-only one, which the caller needs in order to reopen the store
// read-only. The backfill is never worth failing an open over: until it
// finishes, Neighbors uses time, and the next open resumes it. A read that
// meets a long writer (a sync pull, an import) would otherwise fail at
// busy_timeout over work it does not need.
func backfillBestEffort(db *sql.DB) error {
	if err := backfillFactSession(db); err != nil && isReadOnlyErr(err) {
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

// Backfill pacing. A batch of factSessionBatch rowids reads about 50 MB at
// shmem's typical fact size and holds the write lock for tens of
// milliseconds. Between batches the backfill sleeps factSessionYield, longer
// than SQLite's busy handler sleeps between retries (at most 100 ms), so a
// process waiting for the lock gets it: batches run back to back would
// leave a gap of microseconds that a waiter almost never wakes into, and
// it would wait out the whole backfill and fail at busy_timeout. One open
// spends at most factSessionBudget backfilling and leaves the rest to the
// next, so no single command, a hook included, stalls for long on a large
// store. Variables so tests can change them.
var (
	factSessionBatch  int64 = 20_000
	factSessionYield        = 150 * time.Millisecond
	factSessionBudget       = 400 * time.Millisecond
)

// factSessionBatchHook, when set, runs inside each backfill batch's
// transaction, and an error from it fails the batch. Tests use it to make a
// batch hold the lock longer, or fail.
var factSessionBatchHook func() error

// backfillFactSession indexes the facts that were in the store before
// fact_session existed, batch by batch from the resume point in
// fact_session_backfill, for at most factSessionBudget, and deletes the
// resume point when it passes the last fact. Each batch reads and advances the resume point inside its own
// transaction, so a process that stops partway leaves a point the next open
// resumes from, and two processes opening the store at once take turns
// rather than repeat work. Rows the triggers already wrote are kept (INSERT
// OR IGNORE): they come from the same fact, and a fact deleted meanwhile
// has no row to backfill. A no-op when no backfill is pending.
func backfillFactSession(db *sql.DB) error {
	start := time.Now()
	for first := true; ; first = false {
		if !first {
			if time.Since(start) >= factSessionBudget {
				return nil
			}
			time.Sleep(factSessionYield)
		}
		done := false
		if err := withImmediateTx(db, func(c *sql.Conn) error {
			ctx := context.Background()
			var from int64
			err := c.QueryRowContext(ctx, `SELECT done_rid FROM fact_session_backfill`).Scan(&from)
			if err == sql.ErrNoRows {
				done = true
				return nil
			}
			if err != nil {
				return fmt.Errorf("backfill fact_session: %w", err)
			}
			to := from + factSessionBatch
			if factSessionBatchHook != nil {
				if err := factSessionBatchHook(); err != nil {
					return err
				}
			}
			if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO fact_session(rid, session, ts_ms)
				SELECT `+fmt.Sprintf(sessionRow, "f")+` FROM facts f
				WHERE f.rowid > ? AND f.rowid <= ? AND `+fmt.Sprintf(sessionWhen, "f"), from, to); err != nil {
				return fmt.Errorf("backfill fact_session: %w", err)
			}
			var more int
			if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM facts WHERE rowid > ?)`, to).Scan(&more); err != nil {
				return fmt.Errorf("backfill fact_session: %w", err)
			}
			if more == 0 {
				done = true
				_, err = c.ExecContext(ctx, `DELETE FROM fact_session_backfill`)
			} else {
				_, err = c.ExecContext(ctx, `UPDATE fact_session_backfill SET done_rid = ?`, to)
			}
			if err != nil {
				return fmt.Errorf("backfill fact_session: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		if done {
			return nil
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
	if ready, err := s.factSessionReady(); err != nil || !ready {
		return nil, false, err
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
	rows, err := s.db.Query(sessionWindowSQL, session, ts, rid, window, rid, ts, session, ts, rid, window)
	if err != nil {
		return nil, false, fmt.Errorf("session neighbors: %w", err)
	}
	ids, err = scanIDs(rows)
	if err != nil {
		return nil, false, err
	}
	return ids, true, nil
}

// factSessionReady reports whether fact_session can answer for every fact:
// the table exists and its backfill has finished. Until the backfill
// finishes, a session's older facts may have no row, and a same-session
// answer would silently leave them out. The caller holds s.mu.
func (s *FactStore) factSessionReady() (bool, error) {
	if s.noFactSession {
		return false, nil
	}
	var pending int
	if err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM fact_session_backfill)`).Scan(&pending); err != nil {
		return false, fmt.Errorf("session neighbors: %w", err)
	}
	return pending == 0, nil
}

// sessionWindowSQL reads the facts of one session around one of them, in
// capture order: up to a window before it, the fact itself, and up to a
// window after. Both sides are range scans of idx_fact_session_order that
// stop after the window, so the cost does not depend on the session's or
// the store's size. Arguments: session, ts_ms, rid, window, rid, ts_ms,
// session, ts_ms, rid, window.
const sessionWindowSQL = `
	SELECT f.id FROM (
		SELECT * FROM (
			SELECT rid, ts_ms FROM fact_session WHERE session = ? AND (ts_ms, rid) < (?, ?)
			ORDER BY ts_ms DESC, rid DESC LIMIT ?)
		UNION ALL SELECT ?, ?
		UNION ALL SELECT * FROM (
			SELECT rid, ts_ms FROM fact_session WHERE session = ? AND (ts_ms, rid) > (?, ?)
			ORDER BY ts_ms, rid LIMIT ?)
	) t JOIN facts f ON f.rowid = t.rid
	ORDER BY t.ts_ms, t.rid`

// SessionNeighbors returns, for each of ids that belongs to a session (see
// migrateFactSession), the facts within span places of it in that
// session's capture order, the fact itself left out, oldest first. A fact
// with no session row has no entry, and neither does any fact while the
// backfill of fact_session is unfinished (see factSessionReady): unlike
// Neighbors there is no fallback to time across the store. Each fact costs
// two indexed lookups and two range scans of at most span rows, whatever
// the store's size.
func (s *FactStore) SessionNeighbors(ids []types.FactID, span int) (map[types.FactID][]types.FactID, error) {
	if len(ids) == 0 || span <= 0 {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if ready, err := s.factSessionReady(); err != nil || !ready {
		return nil, err
	}
	row, err := s.db.Prepare(`SELECT s.rid, s.session, s.ts_ms
		FROM facts f JOIN fact_session s ON s.rid = f.rowid WHERE f.id = ?`)
	if err != nil {
		return nil, fmt.Errorf("session neighbors: %w", err)
	}
	defer row.Close()
	win, err := s.db.Prepare(sessionWindowSQL)
	if err != nil {
		return nil, fmt.Errorf("session neighbors: %w", err)
	}
	defer win.Close()
	out := make(map[types.FactID][]types.FactID, len(ids))
	for _, id := range ids {
		if _, done := out[id]; done {
			continue
		}
		var rid, ts int64
		var session string
		switch err := row.QueryRow(string(id)).Scan(&rid, &session, &ts); err {
		case nil:
		case sql.ErrNoRows:
			continue
		default:
			return nil, fmt.Errorf("session neighbors: %w", err)
		}
		rows, err := win.Query(session, ts, rid, span, rid, ts, session, ts, rid, span)
		if err != nil {
			return nil, fmt.Errorf("session neighbors: %w", err)
		}
		got, err := scanIDs(rows)
		if err != nil {
			return nil, err
		}
		near := make([]types.FactID, 0, len(got))
		for _, n := range got {
			if n != id {
				near = append(near, n)
			}
		}
		out[id] = near
	}
	return out, nil
}
