package store

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// The log tables activity_log and retrievals carry a ts_ms column beside
// their timestamp: the same moment as UTC milliseconds, the unit the other
// side tables use (fact_times, fact_session). timestamp is datetime('now')
// text with whole seconds, so rows written within one second cannot be
// ordered by it; ts_ms can. timestamp stays as it is, and every reader of
// it is unchanged.
//
// The column is added to existing stores, never to the CREATE TABLE, so a
// fresh store and an upgraded one take the same path. Older binaries keep
// inserting rows without it; an AFTER INSERT trigger fills ts_ms from
// timestamp for any row inserted with it NULL. Rows already in the store
// are filled by a backfill paced like fact_session's (see
// backfillFactSession), since real stores hold about a hundred thousand
// rows in each table.
//
// No schema-version bump: older binaries ignore the column, the index and
// the trigger, and their inserts still work.
//
// The whole migration is best effort. ts_ms is a convenience for ordering,
// not something any read depends on, so no failure here other than a
// read-only database (which Open needs to see, to reopen the store for
// reads) stops the store from opening; whatever did not finish is retried
// on a later open.

// logTsTable describes one log table that gets ts_ms.
type logTsTable struct {
	name    string // the table
	index   string // index on ts_ms
	trigger string // fills ts_ms for inserts that leave it NULL
}

var logTsTables = []logTsTable{
	{name: "activity_log", index: "idx_activity_ts_ms", trigger: "activity_log_ts_ms_ai"},
	{name: "retrievals", index: "idx_retrievals_ts_ms", trigger: "retrievals_ts_ms_ai"},
}

// logTsExpr converts a timestamp column to UTC milliseconds, NULL when
// SQLite cannot parse it. %s is the column reference.
const logTsExpr = `CAST(round(unixepoch(%s, 'subsec') * 1000) AS INTEGER)`

// logTimestampLayout is the text datetime('now') produces, which new
// writes use for timestamp so it reads exactly as before.
const logTimestampLayout = "2006-01-02 15:04:05"

// Backfill pacing, as for fact_session (see factSessionBatch). Log rows
// are small, so a batch is larger; it still holds the write lock for tens
// of milliseconds at most. Variables so tests can change them.
var (
	logTsBatch int64 = 50_000
	logTsYield       = 150 * time.Millisecond
)

// logTsBatchHook and logTsSchemaHook, when set, run inside each backfill
// batch's and each schema transaction's transaction, and an error from
// them fails it. Tests use them to force failures.
var (
	logTsBatchHook  func() error
	logTsSchemaHook func(table string) error
)

// migrateLogTsMs adds ts_ms, its index and its trigger to each log table
// that lacks them, then runs any pending backfill. It returns an error only
// when the database is read-only; any other failure is warned about and
// left for a later open.
func migrateLogTsMs(db *sql.DB, p *openPace) error {
	for _, t := range logTsTables {
		complete, err := logTsSchemaComplete(db, t)
		if err != nil {
			if isReadOnlyErr(err) {
				return err
			}
			warn.Warnf("store", "ts_ms migration of %s skipped, will retry: %v", t.name, err)
			continue
		}
		if complete {
			continue
		}
		if err := migrateLogTsSchema(db, t); err != nil {
			if isReadOnlyErr(err) {
				return err
			}
			warn.Warnf("store", "ts_ms migration of %s skipped, will retry: %v", t.name, err)
		}
	}
	// Probe before taking any lock, so once every backfill is done an open
	// only reads here.
	pending, err := logTsPending(db)
	if err != nil || len(pending) == 0 {
		if isReadOnlyErr(err) {
			return err
		}
		return nil
	}
	// A failed backfill (another process holding the lock past
	// busy_timeout, say) is silent: it is expected now and then, and the
	// next open resumes it.
	if err := backfillLogTs(db, p); err != nil && isReadOnlyErr(err) {
		return err
	}
	return nil
}

// logTsSchemaComplete reports, reading only, whether t has its ts_ms
// column, index and trigger.
func logTsSchemaComplete(db *sql.DB, t logTsTable) (bool, error) {
	var col, objs int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = 'ts_ms'`, t.name).Scan(&col); err != nil {
		return false, fmt.Errorf("probe %s: %w", t.name, err)
	}
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type = 'index' AND name = ?) OR (type = 'trigger' AND name = ?)`,
		t.index, t.trigger).Scan(&objs); err != nil {
		return false, fmt.Errorf("probe %s: %w", t.name, err)
	}
	return col == 1 && objs == 2, nil
}

// migrateLogTsSchema adds whatever of t's ts_ms column, index and trigger
// is missing, in one short transaction, so they commit together or not at
// all. Only the transaction that adds the column schedules the backfill:
// rows inserted after it commits get ts_ms from their writer or the
// trigger, and every row before it is the backfill's.
func migrateLogTsSchema(db *sql.DB, t logTsTable) error {
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		if logTsSchemaHook != nil {
			if err := logTsSchemaHook(t.name); err != nil {
				return err
			}
		}
		// Checked again under the write lock: another process may have
		// added the column while this one waited for it.
		var col int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM pragma_table_info(?) WHERE name = 'ts_ms'`, t.name,
		).Scan(&col); err != nil {
			return fmt.Errorf("migrate %s ts_ms: %w", t.name, err)
		}
		stmts := []string{
			// The backfill's resume points, one row per table still to
			// fill: the highest rowid covered so far.
			`CREATE TABLE IF NOT EXISTS log_ts_backfill (
				tbl      TEXT PRIMARY KEY,
				done_rid INTEGER NOT NULL
			)`,
		}
		if col == 0 {
			stmts = append(stmts,
				`ALTER TABLE `+t.name+` ADD COLUMN ts_ms INTEGER`,
				`INSERT OR REPLACE INTO log_ts_backfill(tbl, done_rid) VALUES ('`+t.name+`', 0)`)
		}
		stmts = append(stmts,
			`CREATE INDEX IF NOT EXISTS `+t.index+` ON `+t.name+`(ts_ms)`,
			`CREATE TRIGGER IF NOT EXISTS `+t.trigger+` AFTER INSERT ON `+t.name+`
				WHEN new.ts_ms IS NULL BEGIN
				UPDATE `+t.name+` SET ts_ms = `+fmt.Sprintf(logTsExpr, "new.timestamp")+`
					WHERE rowid = new.rowid;
			END`)
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				// The column check above runs under the write lock, so a
				// duplicate column cannot come from a race; tolerate it
				// anyway rather than fail on a harmless outcome.
				if strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
					continue
				}
				return fmt.Errorf("migrate %s ts_ms: %w", t.name, err)
			}
		}
		return nil
	})
}

// logTsPending returns the tables whose backfill is unfinished, reading
// only.
func logTsPending(db *sql.DB) ([]string, error) {
	var exists int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'log_ts_backfill'`).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, nil
	}
	rows, err := db.Query(`SELECT tbl FROM log_ts_backfill ORDER BY tbl`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// backfillLogTs fills ts_ms for rows that predate the column, batch by
// batch from each table's resume point in log_ts_backfill, within the
// open's budget (p), sleeping logTsYield between batches so other
// processes get the write lock. Each batch reads and advances its
// resume point inside its own transaction, so a process that stops partway
// leaves a point the next open resumes from, and two processes opening the
// store at once take turns rather than repeat work. Rows that already have
// ts_ms are left alone. A no-op when no backfill is pending.
func backfillLogTs(db *sql.DB, p *openPace) error {
	for {
		if !p.next(logTsYield) {
			return nil
		}
		done := false
		if err := withImmediateTx(db, func(c *sql.Conn) error {
			ctx := context.Background()
			var tbl string
			var from int64
			err := c.QueryRowContext(ctx,
				`SELECT tbl, done_rid FROM log_ts_backfill ORDER BY tbl LIMIT 1`,
			).Scan(&tbl, &from)
			if err == sql.ErrNoRows {
				done = true
				p.light()
				return nil
			}
			if err != nil {
				return fmt.Errorf("backfill ts_ms: %w", err)
			}
			if !isLogTsTable(tbl) {
				// Not ours to fill; drop the stray point so it cannot
				// stall the others.
				p.light()
				_, err := c.ExecContext(ctx, `DELETE FROM log_ts_backfill WHERE tbl = ?`, tbl)
				return err
			}
			if logTsBatchHook != nil {
				if err := logTsBatchHook(); err != nil {
					return err
				}
			}
			to := from + logTsBatch
			var has int
			if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+tbl+` WHERE rowid > ? AND rowid <= ?)`, from, to).Scan(&has); err != nil {
				return fmt.Errorf("backfill %s ts_ms: %w", tbl, err)
			}
			if has == 0 {
				p.light()
			}
			if _, err := c.ExecContext(ctx, `UPDATE `+tbl+` SET ts_ms = `+fmt.Sprintf(logTsExpr, "timestamp")+`
				WHERE rowid > ? AND rowid <= ? AND ts_ms IS NULL`, from, to); err != nil {
				return fmt.Errorf("backfill %s ts_ms: %w", tbl, err)
			}
			var more int
			if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+tbl+` WHERE rowid > ?)`, to).Scan(&more); err != nil {
				return fmt.Errorf("backfill %s ts_ms: %w", tbl, err)
			}
			if more == 0 {
				_, err = c.ExecContext(ctx, `DELETE FROM log_ts_backfill WHERE tbl = ?`, tbl)
			} else {
				_, err = c.ExecContext(ctx, `UPDATE log_ts_backfill SET done_rid = ? WHERE tbl = ?`, to, tbl)
			}
			if err != nil {
				return fmt.Errorf("backfill %s ts_ms: %w", tbl, err)
			}
			// Stop as soon as no table has work left, as pacedBackfill
			// does, rather than yield once more only to find that out.
			if more == 0 {
				var left int
				if err := c.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM log_ts_backfill)`).Scan(&left); err != nil {
					return fmt.Errorf("backfill %s ts_ms: %w", tbl, err)
				}
				done = left == 0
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

func isLogTsTable(name string) bool {
	for _, t := range logTsTables {
		if t.name == name {
			return true
		}
	}
	return false
}

// hasLogTsColumn reports whether table has its ts_ms column, so writers
// know whether to set it. False on any error: the insert without it still
// works, and the trigger, if present, fills it.
func hasLogTsColumn(db *sql.DB, table string) bool {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = 'ts_ms'`, table).Scan(&n); err != nil {
		return false
	}
	return n == 1
}

// logNow returns the current time as a log row's timestamp text and its
// ts_ms, from one clock reading so the two agree.
func logNow() (string, int64) {
	now := time.Now().UTC()
	return now.Format(logTimestampLayout), now.UnixMilli()
}
