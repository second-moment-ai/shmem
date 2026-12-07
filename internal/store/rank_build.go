package store

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// The upgrade window. A store that predates the ranking index has a
// backlog of old facts (below the "low" cursor, see ranking.go), and one
// that predates session tracking has the session backfill left (see
// migrateFactSession). The background paths do both a little at a time,
// in small batches, and on a large store that is slow: every small
// commit rewrites the hash-keyed index pages it touches, so a million
// facts cost hundreds of gigabytes of writes. The upgrade window does it
// in one foreground run instead (BuildRankIndex): the session backfill to
// the end, then the ranking index in batches of RankBuildBatch facts,
// about 2 to 3 minutes per million facts.
//
// A batch that size holds the write lock for seconds, so the build keeps
// other processes' writes (hooks, with a 5 s busy timeout) from failing:
// it sizes each batch from the time per fact of the one before so it
// takes at most about RankBuildMaxBatch, and pauses RankBuildPause between
// batches, longer than SQLite's busy handler sleeps between retries, so a
// waiting writer gets the lock before the next batch. Writes during the
// build may still wait up to a batch.
//
// When the build would take long, the user may put it off. The store then
// carries a deferred marker (SetRankBuildDeferred): until the build runs,
// nothing else indexes the old facts (rankPending reports none), so the
// idle backfill and the detached drain do not grind through them in small
// batches meanwhile. New facts are still indexed as they arrive, and
// pending rows still merged. The marker is a rank_index row, which older
// binaries ignore.

// The build's batch size and pacing (see above): at most RankBuildBatch
// facts and about RankBuildMaxBatch a batch, RankBuildPause between
// batches. Variables so tests can set them.
var (
	RankBuildBatch    = 25_000
	RankBuildMaxBatch = 4 * time.Second
	RankBuildPause    = 150 * time.Millisecond
)

// Rates an estimate uses before the store's own were measured: about
// what a laptop takes per fact for the ranking index and for the session
// backfill on a large store.
const (
	defaultRankPerFact    = 150 * time.Microsecond
	defaultSessionPerFact = 30 * time.Microsecond
)

// rank_index rows of the upgrade window, beside rankIndexRows: optional,
// so a store without them reads as not deferred and not measured.
const (
	// rankDeferredRow: the Unix time the build was put off; absent or 0
	// when it is not.
	rankDeferredRow = "build_deferred"
	// rankRateRow and sessionRateRow: the time per fact, in nanoseconds,
	// the last build or calibration measured.
	rankRateRow    = "build_rank_ns"
	sessionRateRow = "build_session_ns"
)

// rateSampleMin is the fewest facts a batch must cover for its time per
// fact to be kept as the store's rate: a few facts time mostly overhead.
// A variable so tests can set it.
var rateSampleMin = 1000

// UpgradeEstimate is the work an upgrade window has left and how long it
// should take.
type UpgradeEstimate struct {
	// RankFacts is the facts the ranking index lacks (RankBacklog), and
	// SessionFacts about how many the session backfill has left to read.
	RankFacts, SessionFacts int
	// RankPerFact and SessionPerFact are the rates the estimate uses.
	RankPerFact, SessionPerFact time.Duration
	// Measured says the rates were measured on this store (by the
	// calibration or an earlier build), not the defaults.
	Measured bool
}

// Rank, Session and Total are the estimated times.
func (e UpgradeEstimate) Rank() time.Duration {
	return time.Duration(e.RankFacts) * e.RankPerFact
}

func (e UpgradeEstimate) Session() time.Duration {
	return time.Duration(e.SessionFacts) * e.SessionPerFact
}

func (e UpgradeEstimate) Total() time.Duration { return e.Rank() + e.Session() }

// Empty reports whether there is nothing to build.
func (e UpgradeEstimate) Empty() bool { return e.RankFacts == 0 && e.SessionFacts == 0 }

// EstimateUpgrade counts the work left and estimates its time. With
// calibrate it first runs one batch of each kind, kept as progress, and
// times it; otherwise it takes the rates an earlier calibration or build
// measured on this store, or the defaults. A per-fact estimate from one
// full batch has come within about 5% of the whole build's time.
func (s *FactStore) EstimateUpgrade(calibrate bool) (UpgradeEstimate, error) {
	var e UpgradeEstimate
	if s.noRankIndex {
		return e, nil
	}
	rank, sess, measured, err := s.buildRates()
	if err != nil {
		return e, err
	}
	if calibrate && !s.readOnly {
		r, m, err := s.calibrate()
		if err != nil {
			return e, err
		}
		if r.rank > 0 {
			rank = r.rank
		}
		if r.session > 0 {
			sess = r.session
		}
		measured = measured || m
	}
	if e.RankFacts, err = s.RankBacklog(); err != nil {
		return e, err
	}
	if e.SessionFacts, err = s.SessionBackfillLeft(); err != nil {
		return e, err
	}
	e.RankPerFact, e.SessionPerFact, e.Measured = rank, sess, measured
	return e, nil
}

type buildRates struct{ rank, session time.Duration }

// calibrate runs one session backfill batch and one ranking build batch,
// if each has work, and stores the time per fact of each that covered
// enough facts to say. It reports the rates measured (0 for one not) and
// whether any was.
func (s *FactStore) calibrate() (buildRates, bool, error) {
	var r buildRates
	left, err := s.SessionBackfillLeft()
	if err != nil {
		return r, false, err
	}
	if left > 0 {
		start := time.Now()
		s.mu.Lock()
		_, err := factSessionBatchStep(s.db)
		s.mu.Unlock()
		if err != nil {
			return r, false, err
		}
		if n := min(left, int(factSessionBatch)); n >= rateSampleMin {
			r.session = time.Since(start) / time.Duration(n)
		}
	}
	start := time.Now()
	n, err := s.rankBuildStep(RankBuildBatch)
	if err != nil {
		return r, false, err
	}
	if n >= rateSampleMin {
		r.rank = time.Since(start) / time.Duration(n)
	}
	if err := s.saveBuildRates(r); err != nil {
		return r, false, err
	}
	return r, r.rank > 0 || r.session > 0, nil
}

// buildRates returns the rates stored by an earlier calibration or build,
// each falling back to its default, and whether either was stored.
func (s *FactStore) buildRates() (rank, session time.Duration, measured bool, err error) {
	rank, session = defaultRankPerFact, defaultSessionPerFact
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT name, value FROM rank_index WHERE name IN (?, ?)`, rankRateRow, sessionRateRow)
	if err != nil {
		return rank, session, false, fmt.Errorf("read build rates: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var ns int64
		if err := rows.Scan(&name, &ns); err != nil {
			return rank, session, false, err
		}
		if ns <= 0 {
			continue
		}
		measured = true
		if name == rankRateRow {
			rank = time.Duration(ns)
		} else {
			session = time.Duration(ns)
		}
	}
	return rank, session, measured, rows.Err()
}

// saveBuildRates stores the rates measured (those above 0).
func (s *FactStore) saveBuildRates(r buildRates) error {
	if r.rank <= 0 && r.session <= 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := withImmediateTx(s.db, func(c *sql.Conn) error {
		for _, p := range []struct {
			name string
			d    time.Duration
		}{{rankRateRow, r.rank}, {sessionRateRow, r.session}} {
			if p.d <= 0 {
				continue
			}
			if _, err := c.ExecContext(context.Background(), `INSERT OR REPLACE INTO rank_index(name, value) VALUES (?, ?)`, p.name, int64(p.d)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("save build rates: %w", err)
	}
	return nil
}

// SetRankBuildDeferred puts the build of the old facts off (on) until it
// runs, or ends that (off). While it is off nothing changes; while on,
// see rankPending.
func (s *FactStore) SetRankBuildDeferred(on bool) error {
	if s.readOnly || s.noRankIndex {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	err := withImmediateTx(s.db, func(c *sql.Conn) error {
		var err error
		if on {
			_, err = c.ExecContext(context.Background(), `INSERT OR REPLACE INTO rank_index(name, value) VALUES (?, ?)`, rankDeferredRow, time.Now().Unix())
		} else {
			_, err = c.ExecContext(context.Background(), `DELETE FROM rank_index WHERE name = ?`, rankDeferredRow)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("set index build deferred: %w", err)
	}
	return nil
}

// RankBuildDeferred reports whether the build is put off, and since when.
func (s *FactStore) RankBuildDeferred() (since time.Time, deferred bool, err error) {
	if s.noRankIndex {
		return time.Time{}, false, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var at int64
	switch err := s.db.QueryRow(`SELECT value FROM rank_index WHERE name = ?`, rankDeferredRow).Scan(&at); err {
	case nil:
	case sql.ErrNoRows:
		return time.Time{}, false, nil
	default:
		return time.Time{}, false, fmt.Errorf("read index build deferred: %w", err)
	}
	if at <= 0 {
		return time.Time{}, false, nil
	}
	return time.Unix(at, 0), true, nil
}

// RankBuildProgress is what BuildRankIndex reports after each batch.
type RankBuildProgress struct {
	// Stage is "session" for the session backfill, "ranking" for the
	// ranking index.
	Stage string
	// Done is the facts this stage has covered so far, and Left about how
	// many it has left.
	Done, Left int
	// Elapsed is the time since the build started.
	Elapsed time.Duration
}

// BuildRankIndex does the upgrade window's work in the foreground: the
// session backfill to the end, then every fact the ranking index lacks,
// new arrivals first, then the old facts newest first, whether or not the
// build was deferred. Ranking batches are RankBuildBatch facts, cut to
// about RankBuildMaxBatch from the time per fact of the batch before,
// with RankBuildPause between them; each waits for the write lock as any
// writer does, commits, and checkpoints the WAL. progress, if set, is
// called after each batch.
//
// It stops before a batch not expected to finish by deadline (zero is
// none), keeping what it did: the next run resumes there. Once done it
// merges what is pending, clears queued deletes and the deferred marker,
// and reports true. The rates it measured are stored for later estimates.
func (s *FactStore) BuildRankIndex(deadline time.Time, progress func(RankBuildProgress)) (bool, error) {
	if s.readOnly || s.noRankIndex {
		return true, nil
	}
	if progress == nil {
		progress = func(RankBuildProgress) {}
	}
	// A detached drain would only compete in small batches: keep new ones
	// from starting. One already running finishes its batch and sees the
	// work gone.
	if s.dir != "" {
		if release := lockRankBackfill(filepath.Join(s.dir, rankBackfillLock)); release != nil {
			defer release()
		}
	}
	start := time.Now()

	sessLeft, err := s.SessionBackfillLeft()
	if err != nil {
		return false, err
	}
	if sessLeft > 0 {
		total := sessLeft
		done, err := s.FinishSessionBackfill(deadline, func(left int) {
			progress(RankBuildProgress{Stage: "session", Done: max(0, total-left), Left: left, Elapsed: time.Since(start)})
		})
		if err != nil || !done {
			return false, err
		}
	}

	left, err := s.RankBacklog()
	if err != nil {
		return false, err
	}
	var rates buildRates
	size, done := RankBuildBatch, 0
	for {
		if !deadline.IsZero() && rates.rank > 0 && time.Now().Add(time.Duration(size)*rates.rank).After(deadline) {
			return false, s.saveBuildRates(rates)
		}
		t0 := time.Now()
		n, err := s.rankBuildStep(size)
		if err != nil {
			return false, err
		}
		if n == 0 {
			break
		}
		if n >= rateSampleMin {
			rates.rank = time.Since(t0) / time.Duration(n)
		}
		size = rankBuildSize(rates.rank)
		done += n
		if done >= left {
			// Facts arrived meanwhile: count again.
			more, err := s.RankBacklog()
			if err != nil {
				return false, err
			}
			left = done + more
		}
		progress(RankBuildProgress{Stage: "ranking", Done: done, Left: max(0, left-done), Elapsed: time.Since(start)})
		time.Sleep(RankBuildPause)
	}
	if err := s.saveBuildRates(rates); err != nil {
		return false, err
	}
	// Merge what writes left pending meanwhile, and clear queued deletes.
	for {
		s.mu.RLock()
		w, err := s.rankChores()
		s.mu.RUnlock()
		if err != nil {
			return false, fmt.Errorf("index facts for ranking: %w", err)
		}
		if w.pending == 0 && !w.gone {
			break
		}
		s.mu.Lock()
		err = s.rankChoreStep(false, rankPendingMax)
		s.mu.Unlock()
		if err != nil {
			return false, err
		}
	}
	return true, s.SetRankBuildDeferred(false)
}

// rankBuildSize is the size of the next build batch: RankBuildBatch, or
// fewer when the last batch's time per fact says that many would take
// longer than RankBuildMaxBatch, but never so few that the batch stops
// adding its keys to the main tables directly.
func rankBuildSize(perFact time.Duration) int {
	if perFact <= 0 {
		return RankBuildBatch
	}
	return max(rankDirectDF, min(RankBuildBatch, int(RankBuildMaxBatch/perFact)))
}

// rankBuildStep indexes up to size facts the ranking index lacks, new
// arrivals first, deferred or not, in one transaction that waits for the
// write lock, checkpoints the WAL, and returns how many facts it read (0
// when none are left).
func (s *FactStore) rankBuildStep(size int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var high, low bool
	if err := s.db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM fact_arrivals WHERE seq > (SELECT value FROM rank_index WHERE name = 'high')),
		(SELECT value FROM rank_index WHERE name = 'low') > 0`).Scan(&high, &low); err != nil {
		return 0, fmt.Errorf("index facts for ranking: %w", err)
	}
	if !high && !low {
		return 0, nil
	}
	n, err := s.indexRankBatch(high, size, false)
	if err != nil {
		return 0, err
	}
	// Copy the batch's pages into the database now, so the WAL stays
	// small and the next writer's close has nothing to copy.
	_, _ = s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	if n == 0 && high && low {
		// The arrivals were indexed by a write meanwhile.
		return s.indexRankBatch(false, size, false)
	}
	return n, nil
}

// UpgradeStatus is what the hooks read to remind the user of a build:
// whether it is deferred, since when, and the estimate from the rates
// already measured.
type UpgradeStatus struct {
	Deferred   bool
	DeferredAt time.Time
	Estimate   UpgradeEstimate
}

// ReadUpgradeStatus reads the upgrade window's state of the store in dir
// (a MemoryDB's "facts" directory) without writing: it opens the database
// read-only, so it runs no migration and takes no write lock. A store
// that does not exist yet, or has no ranking index, has nothing to build.
func ReadUpgradeStatus(dir string) (UpgradeStatus, error) {
	var st UpgradeStatus
	dbPath := filepath.Join(dir, "shmem.db")
	if _, err := os.Stat(dbPath); err != nil {
		return st, nil
	}
	ro, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro&"+busyTimeoutPragma)
	if err != nil {
		return st, err
	}
	defer ro.Close()
	noRank, err := rankIndexMissing(ro)
	if err != nil || noRank {
		return st, err
	}
	var hasSession int
	if err := ro.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('fact_session', 'fact_session_backfill')`).Scan(&hasSession); err != nil {
		return st, err
	}
	s := &FactStore{db: ro, path: dir, readOnly: true, noFactSession: hasSession < 2}
	if st.DeferredAt, st.Deferred, err = s.RankBuildDeferred(); err != nil {
		return st, err
	}
	st.Estimate, err = s.EstimateUpgrade(false)
	return st, err
}
