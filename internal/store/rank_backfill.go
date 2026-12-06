package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// The idle backfill indexes the ranking index's backlog (see ranking.go)
// while nothing else uses the store, so no ask or write waits on it.
// Long-running processes start it (StartRankBackfill: the MCP server and
// the dashboard through db.Cache, the gateway receiver); short-lived
// ones (hooks, CLI commands) never do.
//
// It works one small batch at a time, in its own short transaction on its
// own handle, and only when the store has been idle for RankIndexIdleGap:
//
//   - in this process, no FactStore of the same directory has had an
//     operation in that time (storeMutex records them), and none is in
//     progress just before a batch starts;
//   - in other processes, no fact has arrived in that time, and the
//     batch's transaction does not wait for another connection's write
//     lock: when one is held it skips and backs off instead of queueing
//     ahead of the holder (tryImmediateTx).
//
// So a foreground write waits for at most one batch, and a foreground
// read, which in WAL mode a writer does not block, not at all. Between
// batches it rests at least RankIndexIdleRest, and three times as long as
// the batch took, so a process blocked behind it soon finds the lock free.
// It sleeps for RankIndexIdlePoll when the backlog is empty, and wakes
// early when a write in this process leaves one.

// RankIndexIdleGap is how long the store must have been idle before the
// backfill runs a batch; RankIndexIdleBatch is how long a batch aims to
// take (its size adapts to the time per fact); RankIndexIdleRest is the
// shortest rest between batches; RankIndexIdlePoll is how often it looks
// for a new backlog when there is none. Package variables so tests and
// benchmarks can set them.
var (
	RankIndexIdleGap   = 2 * time.Second
	RankIndexIdleBatch = 25 * time.Millisecond
	RankIndexIdleRest  = 75 * time.Millisecond
	RankIndexIdlePoll  = time.Minute
)

// rankClock is the backfill's clock for idle times; tests replace it.
var rankClock = time.Now

// storeActivity is what this process knows about the use of one store
// directory, shared by every FactStore opened on it: long-running
// processes reopen their store after each write (db.Cache), so a
// per-handle record would miss most of the traffic.
type storeActivity struct {
	inUse atomic.Int64 // operations in progress
	last  atomic.Int64 // rankClock at the last start or end of one, in ns
	wakeC chan struct{}

	mu     sync.Mutex // guards bf and bfRefs
	bf     *rankBackfill
	bfRefs int
}

var activities sync.Map // cleaned absolute store dir → *storeActivity

func activityFor(dir string) *storeActivity {
	key := dir
	if abs, err := filepath.Abs(dir); err == nil {
		key = abs
	}
	a, _ := activities.LoadOrStore(filepath.Clean(key), &storeActivity{wakeC: make(chan struct{}, 1)})
	return a.(*storeActivity)
}

func (a *storeActivity) begin() {
	if a != nil {
		a.inUse.Add(1)
		a.last.Store(rankClock().UnixNano())
	}
}

func (a *storeActivity) end() {
	if a != nil {
		a.last.Store(rankClock().UnixNano())
		a.inUse.Add(-1)
	}
}

// quietFor returns how long the store has gone unused in this process:
// 0 while an operation is in progress.
func (a *storeActivity) quietFor(now time.Time) time.Duration {
	if a.inUse.Load() > 0 {
		return 0
	}
	return now.Sub(time.Unix(0, a.last.Load()))
}

// wake tells this process's backfill, if any, that there may be a new
// backlog.
func (a *storeActivity) wake() {
	if a == nil {
		return
	}
	select {
	case a.wakeC <- struct{}{}:
	default:
	}
}

// storeMutex is FactStore's lock, recording each operation in the
// directory's storeActivity. The backfill's own handle has none, so its
// work does not count as use.
type storeMutex struct {
	sync.RWMutex
	act *storeActivity
}

func (m *storeMutex) Lock()    { m.act.begin(); m.RWMutex.Lock() }
func (m *storeMutex) Unlock()  { m.RWMutex.Unlock(); m.act.end() }
func (m *storeMutex) RLock()   { m.act.begin(); m.RWMutex.RLock() }
func (m *storeMutex) RUnlock() { m.RWMutex.RUnlock(); m.act.end() }

// StartRankBackfill starts the idle backfill of the ranking index for the
// store directory dir (a MemoryDB's "facts" directory), unless this
// process already runs one for it, and returns the function that stops
// it. The backfill stops once every caller has stopped it, waiting for a
// batch in progress to finish. For long-running processes only.
func StartRankBackfill(dir string) (stop func()) {
	a := activityFor(dir)
	a.mu.Lock()
	if a.bf == nil {
		a.bf = &rankBackfill{
			dir: dir, act: a,
			stop: make(chan struct{}), done: make(chan struct{}),
			size: rankIndexMinBatch, lastSeq: -1,
		}
		go a.bf.run()
	}
	a.bfRefs++
	a.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			a.bfRefs--
			var bf *rankBackfill
			if a.bfRefs == 0 {
				bf, a.bf = a.bf, nil
			}
			a.mu.Unlock()
			if bf != nil {
				close(bf.stop)
				<-bf.done
			}
		})
	}
}

type rankBackfill struct {
	dir        string
	act        *storeActivity
	stop, done chan struct{}

	st       *FactStore // its own handle, opened on first use
	size     int        // facts in the next batch
	lastSeq  int64      // newest arrival seen, -1 before the first look
	seqSince time.Time  // when lastSeq was first seen
	warned   bool
}

// backfillDone is what step returns when there will never be anything
// to do (a read-only store, or one without the index).
const backfillDone = time.Duration(-1)

func (b *rankBackfill) run() {
	defer close(b.done)
	defer func() {
		if b.st != nil {
			b.st.Close()
		}
	}()
	t := time.NewTimer(RankIndexIdleGap)
	defer t.Stop()
	for {
		select {
		case <-b.stop:
			return
		case <-b.act.wakeC:
		case <-t.C:
		}
		d := b.step()
		if d == backfillDone {
			return
		}
		t.Reset(d)
	}
}

// step runs at most one batch, if the store is idle and has a backlog,
// and returns how long to wait before the next step.
func (b *rankBackfill) step() time.Duration {
	if q := b.act.quietFor(rankClock()); q < RankIndexIdleGap {
		return RankIndexIdleGap - q
	}
	if b.st == nil {
		st, err := Open(b.dir)
		if err != nil {
			b.warn(err)
			return RankIndexIdlePoll
		}
		st.mu.act = nil
		if st.readOnly || st.noRankIndex {
			st.Close()
			return backfillDone
		}
		b.st = st
	}
	// Another process writing: wait until it too has been quiet for the
	// gap.
	var seq int64
	if err := b.st.db.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM fact_arrivals`).Scan(&seq); err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	now := rankClock()
	if seq != b.lastSeq {
		b.lastSeq, b.seqSince = seq, now
		return RankIndexIdleGap
	}
	if q := now.Sub(b.seqSince); q < RankIndexIdleGap {
		return RankIndexIdleGap - q
	}
	high, low, err := b.st.rankPending()
	if err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	if !high && !low {
		return RankIndexIdlePoll
	}
	if b.act.inUse.Load() > 0 {
		return RankIndexIdleGap
	}
	start := time.Now()
	n, err := b.st.indexRankBatch(high, b.size, true)
	took := time.Since(start)
	if err != nil {
		if isBusy(err) {
			return RankIndexIdleGap // another process holds the write lock
		}
		b.warn(err)
		return RankIndexIdlePoll
	}
	if n > 0 {
		perFact := max(took/time.Duration(n), time.Microsecond)
		b.size = max(1, min(rankIndexBatch, int(RankIndexIdleBatch/perFact)))
	}
	return max(RankIndexIdleRest, 3*took)
}

// warn reports the backfill's first failure; it keeps retrying quietly.
func (b *rankBackfill) warn(err error) {
	if !b.warned {
		b.warned = true
		warn.Warnf("store", "idle ranking backfill of %s: %v (retrying)", b.dir, err)
	}
}

// tryImmediateTx is withImmediateTx without the wait for a competing
// write lock: when another connection holds it, BEGIN IMMEDIATE fails at
// once with an error isBusy recognizes. The connection's busy_timeout is
// restored before it goes back to the pool.
func tryImmediateTx(db *sql.DB, fn func(*sql.Conn) error) error {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	var timeout int
	if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&timeout); err != nil {
		return err
	}
	if _, err := c.ExecContext(ctx, "PRAGMA busy_timeout = 0"); err != nil {
		return err
	}
	defer c.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", timeout))
	return immediateTxOn(ctx, c, fn)
}

// isBusy reports whether err is SQLite's "database is locked".
func isBusy(err error) bool {
	var se sqlite3.Error
	return errors.As(err, &se) && (se.Code == sqlite3.ErrBusy || se.Code == sqlite3.ErrLocked)
}
