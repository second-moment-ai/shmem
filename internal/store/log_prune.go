package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Log retention: rows of activity_log, retrievals, hook_runs and sessions
// older than SHMEM_LOG_RETENTION (usage.LogRetention; 365 days by
// default, or forever) are deleted by ts_ms (sessions by last_seen), in
// paced batches within the open's budget (openBudget), like the
// backfills. Rows with no ts_ms are kept. A prune that finishes records
// its time in log_meta (last_prune_ms), and the next one starts no sooner
// than logPruneInterval after it; one cut short by the budget records
// nothing, so the next open carries on. Best effort: a failure is left
// for a later open. It needs the usage log schema, which holds the
// prune's time. Deleting a fact leaves its retrievals rows alone.

// Pacing and clock. Variables so tests can change them.
var (
	logPruneInterval       = 24 * time.Hour
	logPruneBatch    int64 = 50_000
	logPruneYield          = 150 * time.Millisecond
	logPruneNow            = time.Now
)

// logPruneTables are the tables pruned, with the column that dates a row.
var logPruneTables = []struct{ table, col string }{
	{"activity_log", "ts_ms"},
	{"retrievals", "ts_ms"},
	{"hook_runs", "ts_ms"},
	{"sessions", "last_seen"},
}

// pruneLogs runs a due prune. It returns an error only when the database
// is read-only.
func pruneLogs(db *sql.DB, p *openPace) error {
	keep, forever, err := usage.LogRetention()
	if err != nil {
		warn.Warnf("store", "%v; keeping logs for the default %s", err, usage.DescribeRetention(keep, false))
	}
	if forever || !usage.SchemaReady(db) {
		return nil
	}
	now := logPruneNow()
	if last, ok := usage.LastPrune(db); ok && now.Sub(last) < logPruneInterval && !last.After(now) {
		return nil
	}
	cut := now.Add(-keep).UnixMilli()
	for _, t := range logPruneTables {
		for {
			// Probe, reading only, before taking a batch's turn: a
			// table with nothing past retention (or nothing left after
			// a partial batch) costs no yield.
			var due int
			if err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM `+t.table+` WHERE `+t.col+` < ?)`, cut).Scan(&due); err != nil {
				return nil
			}
			if due == 0 {
				break
			}
			if !p.next(logPruneYield) {
				return nil // out of budget: the next open carries on
			}
			var n int64
			err := withImmediateTx(db, func(c *sql.Conn) error {
				res, err := c.ExecContext(context.Background(), `DELETE FROM `+t.table+` WHERE rowid IN (
					SELECT rowid FROM `+t.table+` WHERE `+t.col+` < ? LIMIT ?)`, cut, logPruneBatch)
				if err != nil {
					return fmt.Errorf("prune %s: %w", t.table, err)
				}
				n, err = res.RowsAffected()
				return err
			})
			if err != nil {
				if isReadOnlyErr(err) {
					return err
				}
				return nil
			}
			if n == 0 {
				p.light()
			}
			if n < logPruneBatch {
				break
			}
		}
	}
	if err := withImmediateTx(db, func(c *sql.Conn) error {
		return usage.SetLastPrune(connTX{c}, now)
	}); err != nil && isReadOnlyErr(err) {
		return err
	}
	return nil
}
