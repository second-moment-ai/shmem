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

// The idle backfill indexes the ranking index's backlog (see ranking.go),
// and merges term_df_pending, while nothing else uses the store, so asks
// and writes seldom wait on it. Long-running processes start it
// (StartRankBackfill: the MCP server and the dashboard through db.Cache,
// the gateway receiver); short-lived ones (hooks, CLI commands) never do.
//
// It works one batch at a time, in its own short transaction on its own
// handle, and only when the store has been quiet for RankIndexIdleGap:
//
//   - in this process, no FactStore of the same directory has had an
//     operation in that time (storeMutex records them), and none is in
//     progress just before a batch starts;
//   - in other processes, no fact has arrived in that time, and the
//     batch's transaction does not wait for another connection's write
//     lock: when one is held it skips and backs off instead of queueing
//     ahead of the holder (tryImmediateTx).
//
// How much it does depends on how long the store has been quiet. While
// writes are recent (quiet for less than RankIndexIdleLong) a batch aims
// to take RankIndexBusyBatch and the backfill keeps to RankIndexBusyShare
// of the time, so a write that arrives mid-batch is rare and waits only
// milliseconds. Once the store has been quiet for RankIndexIdleLong a
// batch aims at RankIndexIdleBatch, large enough to index facts at close
// to the rate of shmem admin embed, and the backfill takes
// RankIndexIdleShare of the time. Writes that never leave a gap would
// stop it altogether, so after RankIndexMaxWait without a batch it runs a
// small one anyway. A foreground read, which in WAL mode a writer does
// not block, never waits.
//
// Each batch's size adapts to the time per fact its kind of batch took
// last. After each batch the backfill checkpoints the WAL itself, so the
// next short-lived writer's close does not copy the backfill's pages. It
// sleeps for RankIndexIdlePoll when there is nothing to do, and wakes
// early when a write in this process leaves a backlog.

// The backfill's timings (see above). Package variables so tests and
// benchmarks can set them.
var (
	RankIndexIdleGap   = 200 * time.Millisecond
	RankIndexIdleLong  = 2 * time.Second
	RankIndexBusyBatch = 5 * time.Millisecond
	RankIndexIdleBatch = 100 * time.Millisecond
	RankIndexBusyShare = 0.05
	RankIndexIdleShare = 0.5
	RankIndexMaxWait   = time.Second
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
			lastSeq: -1,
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

	st       *FactStore       // its own handle, opened on first use
	lastSeq  int64            // newest arrival seen, -1 before the first look
	seqSince time.Time        // when lastSeq was first seen
	lastRun  time.Time        // when the last batch ended
	perFact  [2]time.Duration // time per fact of the last busy and idle batch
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

// batchSize is how many facts the next batch should index to take about
// target, from the time per fact the last batch of its kind took. With
// no measurement yet, a busy batch starts at one fact and an idle one at
// the smallest that adds its words to term_df directly.
func (b *rankBackfill) batchSize(idle bool, target time.Duration) int {
	k := 0
	if idle {
		k = 1
	}
	if b.perFact[k] <= 0 {
		if idle {
			return rankDirectDF
		}
		return 1
	}
	return max(1, min(rankIndexBatch, int(target/b.perFact[k])))
}

// step runs at most one batch, if the store has been quiet long enough
// and there is work, and returns how long to wait before the next step.
func (b *rankBackfill) step() time.Duration {
	if b.act.inUse.Load() > 0 {
		return RankIndexIdleGap
	}
	now := rankClock()
	quiet := b.act.quietFor(now)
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
		b.lastRun = now
	}
	// Another process writing counts as use too.
	var seq int64
	if err := b.st.db.QueryRow(`SELECT COALESCE(MAX(seq), 0) FROM fact_arrivals`).Scan(&seq); err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	if seq != b.lastSeq {
		b.lastSeq, b.seqSince = seq, now
	}
	quiet = min(quiet, now.Sub(b.seqSince))
	sinceRun := now.Sub(b.lastRun)
	if quiet < RankIndexIdleGap && sinceRun < RankIndexMaxWait {
		return min(RankIndexIdleGap-quiet, RankIndexMaxWait-sinceRun)
	}
	high, low, err := b.st.rankPending()
	if err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	w, err := b.st.rankChores()
	if err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	idle := quiet >= RankIndexIdleLong
	// term_df_pending is merged when it is large, or the store idle: a
	// merge of a few facts rewrites a page per word, as a write would
	// have.
	chores := w.pending >= rankPendingMerge || (idle && w.pending > 0) || (w.gone && !high && !low)
	if !high && !low && !chores {
		if w.pending > 0 {
			return min(RankIndexIdlePoll, RankIndexIdleLong-quiet)
		}
		return RankIndexIdlePoll
	}
	if b.act.inUse.Load() > 0 {
		return RankIndexIdleGap
	}
	start := time.Now()
	n := 0
	if chores {
		err = b.st.rankChoreStep(true)
	} else {
		target := RankIndexBusyBatch
		if idle {
			target = RankIndexIdleBatch
		}
		n, err = b.st.indexRankBatch(high, b.batchSize(idle, target), true)
	}
	took := time.Since(start)
	if err != nil {
		if isBusy(err) {
			return RankIndexIdleGap // another process holds the write lock
		}
		b.warn(err)
		return RankIndexIdlePoll
	}
	if n > 0 {
		k := 0
		if idle {
			k = 1
		}
		b.perFact[k] = max(took/time.Duration(n), time.Microsecond)
	}
	// Copy this batch's pages into the database now, rather than leave
	// them to the next process that closes the store.
	b.st.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	took = time.Since(start)
	b.lastRun = rankClock()
	share := RankIndexBusyShare
	if idle {
		share = RankIndexIdleShare
	}
	return max(time.Millisecond, time.Duration(float64(took)*(1/share-1)))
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
