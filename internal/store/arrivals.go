package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// migrateFactArrivals creates fact_arrivals, the order in which this store
// received its facts: one row per fact, keyed by the fact's rowid, with a
// seq that only ever grows. It is the paging cursor for list_facts_since.
//
// Neither a fact's timestamp nor its rowid can serve. The timestamp is set
// by the machine that wrote the fact, so a fast clock dates a fact in the
// future and a cursor that passes it skips correctly-dated facts that arrive
// later; it also ties within a batch. A rowid is reused when the newest fact
// is deleted, so a fact (or a delete event) written next can land at or
// below a cursor that already passed that rowid. AUTOINCREMENT never reuses
// a seq.
//
// Like fact_times it is a side table kept in step by triggers, so writes
// from older binaries still record their arrival, and it needs no
// schema-version bump. INSERT OR REPLACE covers a rowid freed without the
// delete trigger firing (a REPLACE conflict on facts): the reused rowid's
// new fact gets a new seq. Idempotent; the backfill, in rowid order, runs
// only when the table is first created.
//
// fact_arrivals_epoch holds one random id for the sequence, set when the
// store first records arrivals. A seq means nothing outside the store that
// assigned it, so a client keeps the epoch with its cursor and starts over
// when the server answers with another one: the store was replaced.
func migrateFactArrivals(db *sql.DB) error {
	// Probe before taking any lock, so every open after the first only
	// reads here.
	need, err := factArrivalsMissing(db)
	if err != nil || !need {
		return err
	}
	// BEGIN IMMEDIATE takes the write lock up front, so a process that
	// opens the store at the same moment waits out busy_timeout. A
	// deferred transaction would read first and then upgrade to a write,
	// and in WAL mode that upgrade fails at once with SQLITE_BUSY when
	// another connection has written since the read began.
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var existed int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_arrivals'`,
		).Scan(&existed); err != nil {
			return fmt.Errorf("migrate fact_arrivals: probe: %w", err)
		}
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_arrivals (
				seq INTEGER PRIMARY KEY AUTOINCREMENT,
				rid INTEGER NOT NULL UNIQUE
			)`,
			`CREATE TRIGGER IF NOT EXISTS fact_arrivals_ai AFTER INSERT ON facts BEGIN
				INSERT OR REPLACE INTO fact_arrivals(rid) VALUES (new.rowid);
			END`,
			`CREATE TRIGGER IF NOT EXISTS fact_arrivals_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_arrivals WHERE rid = old.rowid;
			END`,
			`CREATE TABLE IF NOT EXISTS fact_arrivals_epoch (epoch TEXT NOT NULL)`,
			`INSERT INTO fact_arrivals_epoch(epoch) SELECT lower(hex(randomblob(16)))
				WHERE NOT EXISTS (SELECT 1 FROM fact_arrivals_epoch)`,
		}
		// Another process may have created the table while this one waited
		// for the lock; the backfill runs only with the table it creates.
		if existed == 0 {
			stmts = append(stmts, `INSERT INTO fact_arrivals(rid) SELECT rowid FROM facts ORDER BY rowid`)
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate fact_arrivals: %w", err)
			}
		}
		return nil
	})
}

// factArrivalsMissing reports whether the store lacks fact_arrivals or a
// recorded epoch, reading only.
func factArrivalsMissing(db *sql.DB) (bool, error) {
	var tables int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('fact_arrivals', 'fact_arrivals_epoch')`,
	).Scan(&tables); err != nil {
		return false, fmt.Errorf("migrate fact_arrivals: probe: %w", err)
	}
	if tables < 2 {
		return true, nil
	}
	var epochs int
	if err := db.QueryRow(`SELECT count(*) FROM fact_arrivals_epoch`).Scan(&epochs); err != nil {
		return false, fmt.Errorf("migrate fact_arrivals: probe epoch: %w", err)
	}
	return epochs == 0, nil
}

// ErrNoArrivals is FactsArrivedAfter's answer on a store that has no
// arrival record: an older store opened read-only, whose migrations never
// ran. Page it by timestamp (FactsSince).
var ErrNoArrivals = errors.New("store records no arrival order")

// ArrivalEpoch returns the id of this store's arrival sequence (see
// migrateFactArrivals): it changes only when the store is replaced, so a
// cursor saved with another epoch is from a different store. "" when the
// store records none.
func (s *FactStore) ArrivalEpoch() (string, error) {
	if s.noArrivals {
		return "", nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var epoch string
	err := s.db.QueryRow(`SELECT epoch FROM fact_arrivals_epoch LIMIT 1`).Scan(&epoch)
	if err == sql.ErrNoRows || (err != nil && strings.Contains(err.Error(), "no such table")) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("arrival epoch: %w", err)
	}
	return epoch, nil
}

// FactsArrivedAfter pages through facts in the order this store received
// them, starting after the arrival cursor seq (0 for the beginning). A
// non-zero floor keeps only facts stamped in a later second than floor, the
// same bound FactsSince applies; the zero time or the Unix epoch means no
// floor. A non-zero meta keeps only facts whose metadata matches, before
// the limit, as FactsSinceMatching does. It returns at most limit facts (limit must be positive), whether
// more remain, and the cursor to pass next: past the last fact returned or,
// when none remain, past every fact the store holds, so facts the floor
// left out are not scanned again. A seq past every arrival this store
// has recorded comes from a store it replaced; next is then below seq,
// and the caller should start over from 0.
func (s *FactStore) FactsArrivedAfter(seq int64, floor time.Time, limit int, project string, meta types.MetaFilter) (facts []types.Fact, next int64, more bool, err error) {
	if limit <= 0 {
		return nil, seq, false, fmt.Errorf("facts arrived after: limit must be positive")
	}
	if s.noArrivals {
		return nil, seq, false, ErrNoArrivals
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Bound the read by the newest seq assigned so far (AUTOINCREMENT's
	// high-water mark, which deletes never lower), so the cursor returned
	// after a short page never passes a fact written after this read
	// began. A cursor past it is from a store this one replaced: answer
	// with the store's own cursor, which the caller sees go backwards.
	var top sql.NullInt64
	err = s.db.QueryRow(`SELECT seq FROM sqlite_sequence WHERE name = 'fact_arrivals'`).Scan(&top)
	if err != nil && err != sql.ErrNoRows {
		return nil, seq, false, fmt.Errorf("facts arrived after: %w", err)
	}
	if seq > top.Int64 {
		return nil, top.Int64, false, nil
	}
	query := `SELECT a.seq, ` + factColumns + ` FROM fact_arrivals a JOIN facts ON facts.rowid = a.rid
		WHERE a.seq > ? AND a.seq <= ?`
	args := []any{seq, top.Int64}
	if !floor.IsZero() && floor.After(time.Unix(0, 0)) {
		query += ` AND datetime(timestamp) > datetime(?)`
		args = append(args, floor.UTC().Format(time.RFC3339Nano))
	}
	if project != "" {
		cond, condArgs := projectCondition(project)
		query += ` AND ` + cond
		args = append(args, condArgs...)
	}
	if !meta.IsZero() {
		cond, condArgs := meta.SQL("facts.metadata")
		query += ` AND ` + cond
		args = append(args, condArgs...)
	}
	query += ` ORDER BY a.seq ASC LIMIT ?`
	args = append(args, limit+1)

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, seq, false, fmt.Errorf("facts arrived after: %w", err)
	}
	defer rows.Close()
	var seqs []int64
	for rows.Next() {
		var at int64
		f, err := scanFact(prefixScanner{rows, []any{&at}})
		if err != nil {
			return nil, seq, false, err
		}
		facts = append(facts, *f)
		seqs = append(seqs, at)
	}
	if err := rows.Err(); err != nil {
		return nil, seq, false, err
	}
	next = seq
	if len(facts) > limit {
		facts, seqs, more = facts[:limit], seqs[:limit], true
	}
	if len(seqs) > 0 {
		next = seqs[len(seqs)-1]
	}
	if !more {
		next = max(next, top.Int64)
	}
	return facts, next, more, nil
}
