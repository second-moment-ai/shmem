package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	sqlite3 "github.com/mattn/go-sqlite3"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// The idle backfill indexes the ranking index's backlog (see ranking.go),
// and merges term_df_pending, while nothing else uses the store, so asks
// and writes seldom wait on it. A large backlog it hands to the
// background build instead (see below). Long-running processes start it
// (StartRankBackfill: the MCP server and the dashboard through db.Cache,
// the gateway receiver). A short-lived one (a hook, a CLI command) runs
// none, but its write asks for a detached drain when it leaves work (see
// SetRankBackfillSpawner).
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

// rankClock is the backfill's clock, for idle times and for how long a
// batch took; tests replace it. A step reads no other clock, so with this
// one held still every wait it returns is the same from run to run.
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
	perMerge [2]time.Duration // the same for merges of pending facts
	warned   bool
	drained  bool // the last step found nothing it would do now
	detached bool // runs in a process of its own (DrainRankBackfill)
	indexed  bool // the indexed hook was called (noteIndexed)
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
	if idle {
		return sizeFor(b.perFact[1], target, rankDirectDF, rankIndexBatch)
	}
	return sizeFor(b.perFact[0], target, 1, rankIndexBatch)
}

// mergeSize is batchSize for a merge of pending facts. A merge costs a
// few milliseconds per fact on a large store (a page or two per word), so
// a busy one merges about one fact and an idle one a few dozen, rather
// than hold the write lock for seconds.
func (b *rankBackfill) mergeSize(idle bool, target time.Duration) int {
	if idle {
		return sizeFor(b.perMerge[1], target, rankPendingChunk, rankPendingMax)
	}
	return sizeFor(b.perMerge[0], target, 1, rankPendingMax)
}

// sizeFor is how many facts at perFact each fit in target, between 1 and
// most: first before anything was measured.
func sizeFor(perFact, target time.Duration, first, most int) int {
	if perFact <= 0 {
		return first
	}
	return max(1, min(most, int(target/perFact)))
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
	if !b.detached && quiet < RankIndexIdleGap && sinceRun < RankIndexMaxWait {
		return min(RankIndexIdleGap-quiet, RankIndexMaxWait-sinceRun)
	}
	high, low, err := b.st.rankPending()
	if err != nil {
		b.warn(err)
		return RankIndexIdlePoll
	}
	if rankBuildSlotsMax() == 0 {
		low = false // background builds turned off: old facts wait for one
	} else {
		due, err := b.buildDue(high, low)
		if err != nil {
			b.warn(err)
			return RankIndexIdlePoll
		}
		if due {
			return b.build()
		}
	}
	// A build in another process (shmem admin index-build, a drain) has
	// the facts in hand: small batches would only slip into its pauses.
	if (high || low) && !b.detached && rankBackfillRunning(b.dir) {
		return RankBuildRetry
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
		// A drain leaves once nothing is pending; a few left while
		// writes are recent wait for the store to go idle, as here.
		b.drained = w.pending == 0
		b.noteIndexed()
		if w.pending > 0 {
			return min(RankIndexIdlePoll, RankIndexIdleLong-quiet)
		}
		return RankIndexIdlePoll
	}
	if b.act.inUse.Load() > 0 {
		return RankIndexIdleGap
	}
	target, k := RankIndexBusyBatch, 0
	if idle {
		target, k = RankIndexIdleBatch, 1
	}
	start := rankClock()
	n, merged := 0, 0
	if chores {
		size := b.mergeSize(idle, target)
		err = b.st.rankChoreStep(true, int64(size))
		merged = int(min(int64(size), w.pending))
	} else {
		n, err = b.st.indexRankBatch(high, b.batchSize(idle, target), true)
	}
	took := rankClock().Sub(start)
	if err != nil {
		if isBusy(err) {
			return RankIndexIdleGap // another process holds the write lock
		}
		b.warn(err)
		return RankIndexIdlePoll
	}
	if n > 0 {
		b.perFact[k] = max(took/time.Duration(n), time.Microsecond)
	}
	if merged > 0 {
		b.perMerge[k] = max(took/time.Duration(merged), time.Microsecond)
	}
	// Copy this batch's pages into the database now, rather than leave
	// them to the next process that closes the store.
	b.st.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	b.lastRun = rankClock()
	took = b.lastRun.Sub(start)
	share := RankIndexBusyShare
	if b.detached {
		share = RankDrainBusyShare
	}
	if idle {
		share = RankIndexIdleShare
	}
	return max(time.Millisecond, time.Duration(float64(took)*(1/share-1)))
}

// A backfill that finds nothing left to index tells the hook registered
// with SetRankIndexedHook, once in its life: the CLI and shmem-mcp
// remove the nightly build job an earlier version installed for the
// store (see internal/indexjob). A detached drain calls it once it has
// built the store, or at its first step when the store was done already;
// the idle backfill of a long-running process, once its build is done or
// at its first look at a store already done.
var (
	indexedHookMu sync.Mutex
	indexedHook   func(dir string)
)

// SetRankIndexedHook registers f to be called with a store directory
// when a backfill of it (StartRankBackfill, DrainRankBackfill) first
// finds the one-time build done: no facts left to index, old or new, and
// no session tracking left. Old facts kept out of the build count as
// done: the user answered never (SetRankBuildNever), or nothing reads
// the index as this process sees it (SetRankIndexWanted). While
// background builds are off in this process (SetRankBackgroundBuilds(0))
// the hook is never called. f runs on the backfill's goroutine, in a
// drain while it holds the drain lock, so it should not block for long.
func SetRankIndexedHook(f func(dir string)) {
	indexedHookMu.Lock()
	indexedHook = f
	indexedHookMu.Unlock()
}

// noteIndexed calls the indexed hook, at most once per backfill, when
// the step that called it found no ranking work and the session-tracking
// backfill is done too.
func (b *rankBackfill) noteIndexed() {
	if b.indexed || rankBuildSlotsMax() == 0 {
		return
	}
	indexedHookMu.Lock()
	f := indexedHook
	indexedHookMu.Unlock()
	if f == nil {
		return
	}
	if left, err := b.st.SessionBackfillLeft(); err != nil || left > 0 {
		return
	}
	b.indexed = true
	f(b.dir)
}

// The background build. A backlog of RankBuildMinBacklog facts or more
// (old facts below the "low" cursor, arrivals past the writes' budgets,
// the session-tracking backfill) is indexed in the paced large batches of the one-time build
// (buildRankIndex), capped at RankBackgroundMaxBatch each, rather than in
// idle batches: on a large store small commits cost several times the
// time and many times the disk writes. The idle backfill and the detached
// drain run it alike, holding the drain lock so no other process builds
// the same store meanwhile, and at most rankBuildSlotsMax builds run at
// once in a process, whatever the number of stores it holds (a server
// after a deploy). A store waiting for a slot, or for another process's
// build, is left alone meanwhile.
var (
	RankBackgroundMaxBatch = time.Second
	RankBuildMinBacklog    = 1000
	RankBuildRetry         = 5 * time.Second
)

var rankBuildSlots = struct {
	sync.Mutex
	max, used int
}{max: 1}

// SetRankBackgroundBuilds sets how many background builds may run at
// once in this process, across stores: 1 by default, 0 for none, so the
// old facts wait for shmem admin index-build.
func SetRankBackgroundBuilds(n int) {
	rankBuildSlots.Lock()
	rankBuildSlots.max = max(n, 0)
	rankBuildSlots.Unlock()
}

// RankBackgroundBuilds reports the limit SetRankBackgroundBuilds set.
func RankBackgroundBuilds() int { return rankBuildSlotsMax() }

func rankBuildSlotsMax() int {
	rankBuildSlots.Lock()
	defer rankBuildSlots.Unlock()
	return rankBuildSlots.max
}

func acquireRankBuildSlot() bool {
	rankBuildSlots.Lock()
	defer rankBuildSlots.Unlock()
	if rankBuildSlots.used >= rankBuildSlots.max {
		return false
	}
	rankBuildSlots.used++
	return true
}

func releaseRankBuildSlot() {
	rankBuildSlots.Lock()
	rankBuildSlots.used--
	rankBuildSlots.Unlock()
}

// buildDue reports whether the store's backlog is one for the build: at
// least RankBuildMinBacklog facts to index (arrivals, and old facts when
// low says they are wanted) or left for the session backfill. A smaller
// one costs little in idle batches, which yield to writes sooner.
func (b *rankBackfill) buildDue(high, low bool) (bool, error) {
	left, err := b.st.SessionBackfillLeft()
	if err != nil || left >= RankBuildMinBacklog || (!high && !low) {
		return left >= RankBuildMinBacklog, err
	}
	var arrivals, old int64
	err = b.st.db.QueryRow(`SELECT
		(SELECT COALESCE(MAX(seq), 0) FROM fact_arrivals) - (SELECT value FROM rank_index WHERE name = 'high'),
		(SELECT value FROM rank_index WHERE name = 'low')`).Scan(&arrivals, &old)
	if !low {
		old = 0
	}
	return arrivals+old >= int64(RankBuildMinBacklog), err
}

// build runs the background build of the backfill's store to the end, or
// until the backfill is stopped (or, in a drain, RankDrainBuildMaxLife
// passes), when a slot and the drain lock are free; otherwise it leaves
// the store for RankBuildRetry.
func (b *rankBackfill) build() time.Duration {
	if !acquireRankBuildSlot() {
		return RankBuildRetry
	}
	defer releaseRankBuildSlot()
	if !b.detached { // a drain holds the lock already
		release := lockRankBackfill(filepath.Join(b.dir, rankBackfillLock))
		if release == nil {
			return RankBuildRetry
		}
		defer release()
	}
	ctx, cancel := context.WithCancel(context.Background())
	if b.detached {
		ctx, cancel = context.WithTimeout(context.Background(), RankDrainBuildMaxLife)
	}
	defer cancel()
	if b.stop != nil {
		go func() {
			select {
			case <-b.stop:
				cancel()
			case <-ctx.Done():
			}
		}()
	}
	_, err := b.st.buildRankIndex(ctx, nil, RankBackgroundMaxBatch, true)
	b.lastRun = rankClock()
	if err != nil {
		if isBusy(err) {
			return RankIndexIdleGap
		}
		b.warn(err)
		return RankIndexIdlePoll
	}
	return RankIndexIdleGap
}

// A short-lived process (a hook, a CLI command) runs no backfill, and
// one that merged pending facts itself would make its caller wait: about
// 5 ms a fact on a store of a million. So a write in such a process that
// leaves the backfill something to do (rankBacklogged) asks the spawner
// registered with SetRankBackfillSpawner to start one elsewhere, at most
// once per RankBackfillSpawnGap for the store across processes, and not
// while one runs. The CLI's spawner starts a detached
// `shmem admin rank-backfill`, which drains the work (DrainRankBackfill)
// and exits. The write path's own merge past rankPendingMax stays as the
// backstop for when none is started or it falls behind.
var (
	spawnerMu sync.Mutex
	spawner   func(dir string)
)

// RankBackfillSpawnGap is the least time between two requests to start
// a backfill for one store. A variable so tests can set it.
var RankBackfillSpawnGap = 30 * time.Second

// RankDrainMaxLife bounds how long DrainRankBackfill runs, and
// RankDrainBuildMaxLife how long a build in it may: long enough for a
// store of several million facts, so one the user was told is building
// in the background is not left part-done until the next write.
var (
	RankDrainMaxLife      = 10 * time.Minute
	RankDrainBuildMaxLife = time.Hour
)

// RankDrainBusyShare is RankIndexBusyShare for a drain. A drain shares
// no process with asks, and its batches take the write lock without
// waiting for it, so it need not wait for a quiet gap: while writes are
// recent it runs busy batches (RankIndexBusyBatch) for this share of the
// time, keeping up with a hook's writes at the cost of a few
// milliseconds' wait for the writes that land on a batch.
var RankDrainBusyShare = 0.25

// SetRankBackfillSpawner registers f to be called with a store directory
// when a write leaves its ranking index work and no backfill runs for it
// in this process. f must not block. With none registered (the default
// for libraries, tests and long-running processes) nothing is requested.
func SetRankBackfillSpawner(f func(dir string)) {
	spawnerMu.Lock()
	spawner = f
	spawnerMu.Unlock()
}

// rankBackfillLock and rankBackfillStamp are the files, in the store's
// directory, that say a backfill runs (an flock its drain holds) and when
// one was last requested (the stamp's modification time).
const (
	rankBackfillLock  = "rank-backfill.lock"
	rankBackfillStamp = "rank-backfill.requested"
)

// requestBackfill asks the registered spawner for a backfill when the
// write that just ended left work for one (see SetRankBackfillSpawner).
func (s *FactStore) requestBackfill() {
	spawnerMu.Lock()
	f := spawner
	spawnerMu.Unlock()
	if f == nil || s.readOnly || s.noRankIndex || s.dir == "" || s.mu.act == nil {
		return
	}
	a := s.mu.act
	a.mu.Lock()
	running := a.bf != nil
	a.mu.Unlock()
	if running || !s.rankBacklogged() {
		return
	}
	stamp := filepath.Join(s.dir, rankBackfillStamp)
	now := time.Now()
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < RankBackfillSpawnGap && fi.ModTime().Before(now.Add(time.Minute)) {
		return
	}
	if rankBackfillRunning(s.dir) {
		return
	}
	if err := os.WriteFile(stamp, nil, 0o600); err != nil {
		return
	}
	_ = os.Chtimes(stamp, now, now)
	dir := s.dir
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	f(dir)
}

// rankBacklogged reports, reading only, whether the backfill has work a
// busy store should not wait for: facts not yet indexed, rankPendingMerge
// pending facts to merge, or a session backfill large enough for the
// build (RankBuildMinBacklog facts; see buildDue). The last counts
// whatever the user chose for the ranking index (never, or nothing reads
// it): the build still finishes session tracking then, and leaves the
// old facts out of the ranking index. A smaller session backfill the next
// open's batch finishes. The caller may hold s.mu.
func (s *FactStore) rankBacklogged() bool {
	if left, err := s.sessionBackfillLeftLocked(); err == nil && left >= RankBuildMinBacklog {
		return true
	}
	high, low, err := s.rankPending()
	if err != nil {
		return false
	}
	if high || low {
		return true
	}
	w, err := s.rankChores()
	return err == nil && w.pending >= rankPendingMerge
}

// DrainRankBackfill runs the idle backfill for the store directory dir
// in the foreground until nothing is left to index or merge, or for at
// most RankDrainMaxLife, then returns. It yields the write lock as the
// backfill does and keeps to RankDrainBusyShare of the time while writes
// are recent, so the writes of other processes wait on it seldom and
// briefly. When another drain of dir runs it returns at once. For the
// detached process a short-lived one starts (see SetRankBackfillSpawner).
//
// A write that commits while a drain holds its lock asks for no other
// (requestBackfill), and one that commits within RankBackfillSpawnGap of
// the request that started it asks for none either. So before it returns,
// a drain removes the request stamp and releases the lock, then looks
// once more: work that arrived meanwhile (the next chunk of an import,
// say) it drains itself, and anything later gets a drain of its own.
// Where there is no lock (Windows), the stamp is the only throttle on
// spawns, so it stays and later writes wait out RankBackfillSpawnGap.
func DrainRankBackfill(dir string) error {
	b := &rankBackfill{dir: dir, act: activityFor(dir), lastSeq: -1, detached: true}
	defer func() {
		if b.st != nil {
			b.st.Close()
		}
	}()
	deadline := time.Now().Add(RankDrainMaxLife)
	for {
		release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
		if release == nil {
			return nil
		}
		finished := b.drainUntil(deadline)
		if rankBackfillLocks {
			_ = os.Remove(filepath.Join(dir, rankBackfillStamp))
		}
		release()
		if !finished || b.st == nil || !b.st.rankBacklogged() {
			return nil
		}
	}
}

// rankDrainDrained, when set, is called each time a drain finds nothing
// to do, while it still holds its lock. For tests.
var rankDrainDrained func()

// drainUntil steps the backfill until it finds nothing to do (true), or
// until deadline or a store it can never work on (false).
func (b *rankBackfill) drainUntil(deadline time.Time) bool {
	for {
		b.drained = false
		d := b.step()
		if d == backfillDone {
			return false
		}
		if b.drained {
			if rankDrainDrained != nil {
				rankDrainDrained()
			}
			return true
		}
		left := time.Until(deadline)
		if left <= 0 {
			return false
		}
		time.Sleep(min(d, left))
	}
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
