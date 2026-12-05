package store

import (
	"context"
	"database/sql"
	"fmt"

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
// rewritten. Idempotent; the backfill runs only when the table is first
// created.
func migrateFactSession(db *sql.DB) error {
	// Probe before taking any lock, so every open after the first only
	// reads here.
	need, err := factSessionMissing(db)
	if err != nil || !need {
		return err
	}
	// One transaction, so the table never commits without its backfill
	// (see migrateFactTimes).
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var existed int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_session'`,
		).Scan(&existed); err != nil {
			return fmt.Errorf("migrate fact_session: probe: %w", err)
		}
		// The CASE keeps json_extract off metadata that is not valid JSON,
		// where it would raise an error and abort the write that fired the
		// trigger; AND does not promise to short-circuit.
		const (
			sid  = `(CASE WHEN json_valid(%[1]s.metadata) THEN json_extract(%[1]s.metadata, '$.session_id') END)`
			when = sid + ` <> '' AND unixepoch(%[1]s.timestamp) IS NOT NULL`
			row  = `%[1]s.rowid, ` + sid + `, CAST(round(unixepoch(%[1]s.timestamp, 'subsec') * 1000) AS INTEGER)`
		)
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_session (
				rid     INTEGER PRIMARY KEY,
				session TEXT NOT NULL,
				ts_ms   INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_session_order ON fact_session(session, ts_ms, rid)`,
			`CREATE TRIGGER IF NOT EXISTS fact_session_ai AFTER INSERT ON facts
				WHEN ` + fmt.Sprintf(when, "new") + ` BEGIN
				INSERT OR REPLACE INTO fact_session(rid, session, ts_ms) VALUES (` + fmt.Sprintf(row, "new") + `);
			END`,
			`CREATE TRIGGER IF NOT EXISTS fact_session_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_session WHERE rid = old.rowid;
			END`,
			`CREATE TRIGGER IF NOT EXISTS fact_session_au AFTER UPDATE OF timestamp, metadata ON facts BEGIN
				DELETE FROM fact_session WHERE rid = old.rowid;
				INSERT INTO fact_session(rid, session, ts_ms) SELECT ` + fmt.Sprintf(row, "new") + `
					WHERE ` + fmt.Sprintf(when, "new") + `;
			END`,
		}
		// Another process may have created the table while this one waited
		// for the lock; the backfill runs only with the table it creates.
		if existed == 0 {
			stmts = append(stmts, `INSERT OR REPLACE INTO fact_session(rid, session, ts_ms)
				SELECT `+fmt.Sprintf(row, "f")+` FROM facts f WHERE `+fmt.Sprintf(when, "f"))
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate fact_session: %w", err)
			}
		}
		return nil
	})
}

// factSessionMissing reports whether the store lacks fact_session, its
// index, or any of its triggers, reading only.
func factSessionMissing(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type='table' AND name='fact_session') OR
		(type='index' AND name='idx_fact_session_order') OR
		(type='trigger' AND name IN ('fact_session_ai', 'fact_session_ad', 'fact_session_au'))`,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("migrate fact_session: probe: %w", err)
	}
	return n < 5, nil
}

// sessionNeighbors returns the facts around the fact at rid within its own
// session, in capture order: up to window before it, the fact itself, and
// up to window after. ok is false when the fact has no session row, so the
// caller falls back to time across the store. The caller holds s.mu.
func (s *FactStore) sessionNeighbors(rid int64, window int) (ids []types.FactID, ok bool, err error) {
	if s.noFactSession {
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
