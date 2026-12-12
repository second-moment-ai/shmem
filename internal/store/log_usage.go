package store

import (
	"context"
	"database/sql"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// The usage log (see internal/usage) extends activity_log and retrievals
// with read columns and adds hook_runs, sessions and log_meta. Like the
// ts_ms columns (log_ts.go) it is added beside the store's schema, with no
// schema-version bump, so older binaries open the store and keep logging
// the old way.
//
// The migration is best effort. Nothing a read or write of facts needs
// depends on it, so no failure here other than a read-only database stops
// the store from opening: the store opens, its usage writes are skipped
// (FactStore.usageLog stays false), and the next open retries. A
// long-lived process (the MCP server) keeps its store open, so it logs
// no usage columns until it restarts.

// usageLogSchemaHook, when set, runs inside the migration's transaction,
// and an error from it fails the migration. Tests use it.
var usageLogSchemaHook func() error

// migrateUsageLog adds the usage log schema when its version mark is
// missing. It returns an error only when the database is read-only.
func migrateUsageLog(db *sql.DB) error {
	if usage.SchemaReady(db) {
		return nil
	}
	err := withImmediateTx(db, func(c *sql.Conn) error {
		if usageLogSchemaHook != nil {
			if err := usageLogSchemaHook(); err != nil {
				return err
			}
		}
		// Checked again under the write lock: another process may have
		// finished it while this one waited.
		x := connTX{c}
		if usage.SchemaReady(x) {
			return nil
		}
		return usage.Migrate(x)
	})
	if err != nil {
		if isReadOnlyErr(err) {
			return err
		}
		warn.Warnf("store", "usage log migration skipped, will retry: %v", err)
	}
	return nil
}

// connTX adapts a *sql.Conn (inside withImmediateTx) to usage.DBTX.
type connTX struct{ c *sql.Conn }

func (x connTX) Exec(q string, args ...any) (sql.Result, error) {
	return x.c.ExecContext(context.Background(), q, args...)
}

func (x connTX) Query(q string, args ...any) (*sql.Rows, error) {
	return x.c.QueryContext(context.Background(), q, args...)
}

func (x connTX) QueryRow(q string, args ...any) *sql.Row {
	return x.c.QueryRowContext(context.Background(), q, args...)
}

// usageWrites reports whether this store writes usage rows: the schema is
// in place, ts_ms with it, and recording is on (SHMEM_USAGE).
func (s *FactStore) usageWrites() bool {
	return s.usageLog && s.activityTsMs && s.retrievalsTsMs && usage.Enabled()
}

// LogRead records one read: its activity_log row, as LogActivityWithStatus
// writes it, carrying r's usage columns (see usage.InsertRead) when r is
// a recorded read (non-nil, with an id) and the store writes usage. The
// row and its session upsert are one transaction. If that write fails,
// the plain row is written instead, so the read is still counted; an
// error is returned only when that fails too. A write that failed because
// another process held the lock past busy_timeout is not retried: the
// plain row would wait as long again for the same lock, and a read's
// caller (`shmem query`, before it prints) would wait twice.
//
// One read is one row: the read paths call this in place of
// LogActivityWithStatus, never both.
func (s *FactStore) LogRead(eventType, status, callerUser, callerAgent string, r *usage.Read) error {
	if r == nil || r.ID == "" || !s.usageWrites() {
		return s.LogActivityWithStatus(eventType, status, callerUser, callerAgent)
	}
	ts, tsMs := logNow()
	err := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		// BEGIN IMMEDIATE: InsertRead reads sessions (to guess a missing
		// session) before it inserts, and in a deferred transaction a
		// commit by another process between the two fails the insert
		// with SQLITE_BUSY_SNAPSHOT, which busy_timeout does not wait
		// out; the read then lost its usage columns.
		return withImmediateTx(s.db, func(c *sql.Conn) error {
			return usage.InsertRead(connTX{c}, r, usage.LogRow{
				EventType: eventType, Status: status, CallerUser: callerUser, CallerAgent: callerAgent,
				Timestamp: ts, TsMs: tsMs,
			})
		})
	}()
	if err != nil {
		if sqlitedrv.IsBusy(err) {
			// The lock is still held: the plain row would wait out
			// busy_timeout a second time and fail the same way.
			return err
		}
		return s.LogActivityWithStatus(eventType, status, callerUser, callerAgent)
	}
	return nil
}

// LogReadRetrievals records the facts a read returned, one retrievals row
// each as LogRetrievals writes them, and, when r is a recorded read and
// the store writes usage, with the read's id, each fact's rank, whether
// the answer cited it, and a cited fact's origin (see usage.RetrievalRows,
// which also adds a row for each cited fact the read did not return). A
// failed write falls back to LogRetrievals' plain rows, except one that
// failed on a busy lock (see LogRead).
func (s *FactStore) LogReadRetrievals(eventType string, factIDs []string, queryString, callerUser, callerAgent string, r *usage.Read) error {
	if r == nil || r.ID == "" || !s.usageWrites() {
		return s.LogRetrievals(eventType, factIDs, queryString, callerUser, callerAgent)
	}
	rows := usage.RetrievalRows(factIDs, r.Cites)
	if len(rows) == 0 {
		return nil
	}
	var qArg any
	if queryString != "" {
		qArg = queryString
	}
	ts, tsMs := logNow()
	err := func() error {
		s.mu.Lock()
		defer s.mu.Unlock()
		// BEGIN IMMEDIATE, as in AddWithLog: a deferred transaction's
		// first INSERT can fail at once with SQLITE_BUSY rather than
		// wait out busy_timeout, and the read then lost its usage
		// columns to the plain fallback.
		return withImmediateTx(s.db, func(c *sql.Conn) error {
			stmt, err := c.PrepareContext(context.Background(), `INSERT INTO retrievals (fact_id, query_string, event_type, caller_user, caller_agent,
			timestamp, ts_ms, read_id, rank, cited, origin) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
			if err != nil {
				return err
			}
			defer stmt.Close()
			for _, row := range rows {
				var rank, origin any
				if row.Rank > 0 {
					rank = row.Rank
				}
				if row.Origin != "" {
					origin = row.Origin
				}
				cited := 0
				if row.Cited {
					cited = 1
				}
				if _, err := stmt.Exec(row.FactID, qArg, eventType, callerUser, callerAgent, ts, tsMs,
					r.ID, rank, cited, origin); err != nil {
					return err
				}
			}
			return nil
		})
	}()
	if err != nil {
		if sqlitedrv.IsBusy(err) {
			return err // as in LogRead: no second wait for the same lock
		}
		return s.LogRetrievals(eventType, factIDs, queryString, callerUser, callerAgent)
	}
	return nil
}

// UsageLogReady reports whether this store writes usage rows (see
// usageWrites), so a caller can skip preparing one.
func (s *FactStore) UsageLogReady() bool { return s.usageWrites() }
