package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// setBuild sets the build's batch size, rate sample and pause for one
// test.
func setBuild(t *testing.T, batch, sample int, pause time.Duration) {
	t.Helper()
	b, c, m, p := RankBuildBatch, RankCalibrateBatch, rateSampleMin, RankBuildPause
	t.Cleanup(func() { RankBuildBatch, RankCalibrateBatch, rateSampleMin, RankBuildPause = b, c, m, p })
	RankBuildBatch, RankCalibrateBatch, rateSampleMin, RankBuildPause = batch, batch, sample, pause
}

// A batch is RankBuildBatch facts unless the last one's time per fact
// says that many would pass RankBuildMaxBatch, and never fewer than a
// batch that writes the main tables directly.
func TestRankBuildSize_CapsBatchTime(t *testing.T) {
	for _, c := range []struct {
		perFact time.Duration
		want    int
	}{
		{0, 25_000},                      // nothing measured yet
		{100 * time.Microsecond, 25_000}, // 40,000 would fit: capped at the batch
		{160 * time.Microsecond, 25_000}, // exactly 4 s
		{200 * time.Microsecond, 20_000},
		{time.Millisecond, 4_000},
		{time.Second, rankDirectDF}, // a slow store still writes directly
	} {
		if got := rankBuildSize(c.perFact); got != c.want {
			t.Errorf("rankBuildSize(%s) = %d, want %d", c.perFact, got, c.want)
		}
	}
}

// The estimate is the facts left times the time per fact: the defaults
// until a rate was measured, then the store's own.
func TestEstimateUpgrade_CountsAndRates(t *testing.T) {
	e := UpgradeEstimate{RankFacts: 1_000_000, SessionFacts: 1_000_000, RankPerFact: 140 * time.Microsecond, SessionPerFact: 29 * time.Microsecond}
	if got, want := e.Total(), 169*time.Second; got != want {
		t.Errorf("Total = %s, want %s", got, want)
	}

	dir := olderStore(t, 300)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	est, err := s.EstimateUpgrade(false)
	if err != nil {
		t.Fatal(err)
	}
	if est.RankFacts != 300 || est.Measured || est.RankPerFact != defaultRankPerFact {
		t.Errorf("estimate before any measurement = %+v, want 300 facts at the default rate", est)
	}
	if got, want := est.Rank(), 300*defaultRankPerFact; got != want {
		t.Errorf("Rank() = %s, want %s", got, want)
	}
	if err := s.saveBuildRates(buildRates{rank: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	est, err = s.EstimateUpgrade(false)
	if err != nil {
		t.Fatal(err)
	}
	if !est.Measured || est.RankPerFact != time.Millisecond || est.SessionPerFact != defaultSessionPerFact {
		t.Errorf("estimate with a stored rate = %+v, want the stored rank rate and the default session rate", est)
	}
	if got := est.Total(); got != 300*time.Millisecond {
		t.Errorf("Total = %s, want 300ms", got)
	}
}

// Calibrating runs a first batch of RankCalibrateBatch facts, smaller
// than a build batch, keeps it as progress, and measures the store's rate
// from it.
func TestEstimateUpgrade_Calibrates(t *testing.T) {
	setBuild(t, 1000, 50, 0)
	RankCalibrateBatch = 100
	dir := olderStore(t, 250)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	est, err := s.EstimateUpgrade(true)
	if err != nil {
		t.Fatal(err)
	}
	if est.RankFacts != 150 {
		t.Errorf("facts left after calibrating = %d, want 150 (the calibration batch of 100 kept, not a build batch of 1000)", est.RankFacts)
	}
	if !est.Measured || est.RankPerFact <= 0 || est.RankPerFact == defaultRankPerFact {
		t.Errorf("estimate = %+v, want a rate measured on this store", est)
	}
	// Stored for estimates that do not calibrate (the hooks' reminder).
	again, err := s.EstimateUpgrade(false)
	if err != nil {
		t.Fatal(err)
	}
	if again.RankPerFact != est.RankPerFact {
		t.Errorf("stored rate = %s, want the calibrated %s", again.RankPerFact, est.RankPerFact)
	}
}

// While the build is deferred, nothing but the build indexes the old
// facts: not a write, not IndexRanking, not the idle backfill, not a
// detached drain. New facts are still indexed as they arrive. The build
// then does them all and clears the marker.
func TestRankBuildDeferred_OnlyTheBuildIndexesOldFacts(t *testing.T) {
	setBuild(t, 100, 10, 0)
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond)
	const old = 300
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetRankBuildDeferred(true); err != nil {
		t.Fatal(err)
	}
	if _, deferred, err := s.RankBuildDeferred(); err != nil || !deferred {
		t.Fatalf("RankBuildDeferred = %v, %v; want deferred", deferred, err)
	}

	// A write indexes its own fact, and only it.
	if err := s.Add(types.Fact{ID: "new-1", Source: types.SourceLLM, Timestamp: time.Now(), Content: "fresh fact about new_ident"}); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "new ident"); len(got) != 1 {
		t.Errorf("new fact's identifier links %v, want the new fact indexed", got)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := backlog(t, s); got != old {
		t.Fatalf("backlog after a write and IndexRanking = %d, want the %d old facts left", got, old)
	}

	// A detached drain finds nothing to do and returns.
	done := make(chan error, 1)
	go func() { done <- DrainRankBackfill(dir) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("drain did not return while the old facts are deferred")
	}
	// The idle backfill of a long-running process leaves them too.
	stop := StartRankBackfill(dir)
	time.Sleep(200 * time.Millisecond)
	stop()
	if got := backlog(t, s); got != old {
		t.Fatalf("backlog after a drain and the idle backfill = %d, want %d", got, old)
	}
	// Nor does a write ask for a drain for them.
	if s.rankBacklogged() {
		t.Error("rankBacklogged with only deferred facts left; a write would spawn a drain for nothing")
	}

	var stages []string
	ok, err := s.BuildRankIndex(context.Background(), func(p RankBuildProgress) {
		if p.Done > RankBuildBatch*len(stages)+RankBuildBatch {
			t.Errorf("progress %+v: a batch larger than %d", p, RankBuildBatch)
		}
		stages = append(stages, p.Stage)
	})
	if err != nil || !ok {
		t.Fatalf("BuildRankIndex = %v, %v; want done", ok, err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("backlog after the build = %d, want 0", got)
	}
	if len(stages) != 3 {
		t.Errorf("progress calls = %v, want one per batch of 100 (3)", stages)
	}
	if _, deferred, _ := s.RankBuildDeferred(); deferred {
		t.Error("deferred marker still set after the build")
	}
	st, err := s.TermStats([]string{"step"})
	if err != nil {
		t.Fatal(err)
	}
	if st.Docs != old+1 || st.DF["step"] != old {
		t.Errorf("TermStats = %+v, want every fact counted once", st)
	}
}

// The build finishes the session backfill first, then the ranking index,
// reporting each.
func TestBuildRankIndex_SessionThenRanking(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	pace(t, 40, 0, 0)
	dir := olderStore(t, 200)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	dropFactSession(t, s)
	s.Close()
	if s, err = Open(dir); err != nil { // one session batch of 40
		t.Fatal(err)
	}
	defer s.Close()
	left, err := s.SessionBackfillLeft()
	if err != nil || left != 160 {
		t.Fatalf("SessionBackfillLeft = %d, %v; want 160", left, err)
	}
	var seen []RankBuildProgress
	ok, err := s.BuildRankIndex(context.Background(), func(p RankBuildProgress) { seen = append(seen, p) })
	if err != nil || !ok {
		t.Fatalf("BuildRankIndex = %v, %v; want done", ok, err)
	}
	if len(seen) != 5 || seen[0].Stage != "session" || seen[3].Stage != "session" || seen[3].Left != 0 || seen[4].Stage != "ranking" || seen[4].Done != 200 {
		t.Errorf("progress = %+v, want 4 session batches then 1 ranking batch", seen)
	}
	if left, _ := s.SessionBackfillLeft(); left != 0 {
		t.Errorf("session backfill left %d, want 0", left)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("backlog = %d, want 0", got)
	}
}

// A build stops before a batch not expected to finish by its deadline,
// and the next resumes where it stopped.
func TestBuildRankIndex_DeadlineResumes(t *testing.T) {
	setBuild(t, 100, 10, 0)
	dir := olderStore(t, 500)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(time.Nanosecond))
	defer cancel()
	ok, err := s.BuildRankIndex(ctx, nil)
	if err != nil || ok {
		t.Fatalf("BuildRankIndex past its deadline = %v, %v; want stopped", ok, err)
	}
	if got := backlog(t, s); got != 400 {
		t.Errorf("backlog after one batch = %d, want 400", got)
	}
	if ok, err := s.BuildRankIndex(context.Background(), nil); err != nil || !ok {
		t.Fatalf("resumed build = %v, %v", ok, err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("backlog after resuming = %d, want 0", got)
	}
}

// The hooks read the state without opening the store for writing.
func TestReadUpgradeStatus(t *testing.T) {
	if st, err := ReadUpgradeStatus(filepath.Join(tempDir(t), "none")); err != nil || st.Deferred || !st.Estimate.Empty() {
		t.Errorf("missing store: %+v, %v; want nothing to build", st, err)
	}
	dir := olderStore(t, 120)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRankBuildDeferred(true); err != nil {
		t.Fatal(err)
	}
	s.Close()
	before, _ := os.Stat(filepath.Join(dir, "shmem.db"))
	st, err := ReadUpgradeStatus(dir)
	if err != nil {
		t.Fatal(err)
	}
	if !st.Deferred || st.Estimate.RankFacts != 120 || time.Since(st.DeferredAt) > time.Minute {
		t.Errorf("status = %+v, want deferred with 120 facts", st)
	}
	after, _ := os.Stat(filepath.Join(dir, "shmem.db"))
	if before.ModTime() != after.ModTime() {
		t.Error("ReadUpgradeStatus wrote to the database")
	}
}

// The build's first batch is sized from the rate already measured, so a
// slow store keeps to RankBuildMaxBatch from the start.
func TestBuildRankIndex_FirstBatchFromStoredRate(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	saved := RankBuildMaxBatch
	t.Cleanup(func() { RankBuildMaxBatch = saved })
	RankBuildMaxBatch = 100 * time.Millisecond
	dir := olderStore(t, 300)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// As if calibration had measured 1 ms a fact: 100 facts fit.
	if err := s.saveBuildRates(buildRates{rank: time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	var first int
	if _, err := s.BuildRankIndex(context.Background(), func(p RankBuildProgress) {
		if first == 0 {
			first = p.Done
		}
	}); err != nil {
		t.Fatal(err)
	}
	if first != 100 {
		t.Errorf("first batch = %d facts, want 100 (from the stored rate)", first)
	}
}

// A finished build truncates the WAL, which otherwise keeps the size of
// its largest batch; a never marker it finds is cleared.
func TestBuildRankIndex_TruncatesWALAndClearsNever(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	dir := olderStore(t, 600)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetRankBuildNever(true); err != nil {
		t.Fatal(err)
	}
	if never, _ := s.RankBuildNever(); !never {
		t.Fatal("never not recorded")
	}
	if _, deferred, _ := s.RankBuildDeferred(); !deferred {
		t.Error("never did not defer the build")
	}
	if st, err := ReadUpgradeStatus(dir); err != nil || !st.Never {
		t.Errorf("ReadUpgradeStatus = %+v, %v; want never", st, err)
	}
	if ok, err := s.BuildRankIndex(context.Background(), nil); err != nil || !ok {
		t.Fatalf("BuildRankIndex = %v, %v", ok, err)
	}
	if never, _ := s.RankBuildNever(); never {
		t.Error("never still set after a build")
	}
	fi, err := os.Stat(filepath.Join(dir, "shmem.db-wal"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() != 0 {
		t.Errorf("WAL after the build = %d bytes, want truncated", fi.Size())
	}
}

// With nothing reading the ranking index (SetRankIndexWanted says so),
// the background paths leave the old facts, as for a deferred build, and
// new arrivals are still indexed. The predicate is asked every time, so
// turning a reader back on brings the old facts back at once; the build
// itself ignores it.
func TestRankIndexWanted_GatesOldFacts(t *testing.T) {
	wanted := false
	SetRankIndexWanted(func() bool { return wanted })
	t.Cleanup(func() { SetRankIndexWanted(nil) })
	const old = 200
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Add(types.Fact{ID: "new-1", Source: types.SourceLLM, Timestamp: time.Now(), Content: "fresh fact about new_ident"}); err != nil {
		t.Fatal(err)
	}
	if got := identIDs(t, s, "new ident"); len(got) != 1 {
		t.Errorf("new fact not indexed with the readers off: %v", got)
	}
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if got := backlog(t, s); got != old {
		t.Fatalf("backlog with the readers off = %d, want the %d old facts left", got, old)
	}
	if s.rankBacklogged() {
		t.Error("a write would spawn a drain for facts nothing reads")
	}
	if _, deferred, _ := s.RankBuildDeferred(); deferred {
		t.Error("the predicate persisted a deferred marker")
	}

	wanted = true
	if _, err := s.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("backlog once a reader is back = %d, want 0", got)
	}
}

// A cancelled build (Ctrl-C) stops before its next batch, keeps what it
// did, and the next resumes.
func TestBuildRankIndex_CancelStops(t *testing.T) {
	setBuild(t, 100, 10, 0)
	dir := olderStore(t, 500)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx, cancel := context.WithCancel(context.Background())
	ok, err := s.BuildRankIndex(ctx, func(RankBuildProgress) { cancel() })
	if err != nil || ok {
		t.Fatalf("cancelled BuildRankIndex = %v, %v; want stopped", ok, err)
	}
	if got := backlog(t, s); got != 400 {
		t.Errorf("backlog after cancel = %d, want 400", got)
	}
	if ok, err := s.BuildRankIndex(context.Background(), nil); err != nil || !ok {
		t.Fatalf("resumed build = %v, %v", ok, err)
	}
}

// Without a measured rate, the first batch is a calibration batch, not a
// full build batch, so it cannot hold the write lock past a writer's
// busy timeout on a slow machine.
func TestBuildRankIndex_FirstBatchCalibrates(t *testing.T) {
	setBuild(t, 300, 10, 0)
	old := RankCalibrateBatch
	RankCalibrateBatch = 100
	t.Cleanup(func() { RankCalibrateBatch = old })
	dir := olderStore(t, 500)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var first int
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _ = s.BuildRankIndex(ctx, func(p RankBuildProgress) {
		if p.Stage == "ranking" && first == 0 {
			first = p.Done
			cancel()
		}
	})
	if first != 100 {
		t.Errorf("first batch = %d facts, want the calibration batch, 100", first)
	}
}

// A large store that predates the index, opened by a binary that has it,
// starts with its build deferred: an upgrade run by an older binary
// offered no build, and the background paths must not grind through the
// old facts in small batches meanwhile. A smaller one is left to them.
func TestRankIndex_LargeOlderStoreDefersOnFirstOpen(t *testing.T) {
	old := RankAutoDeferMin
	t.Cleanup(func() { RankAutoDeferMin = old })
	for _, c := range []struct {
		facts, min int
		want       bool
	}{{300, 200, true}, {300, 400, false}} {
		RankAutoDeferMin = c.min
		dir := olderStore(t, c.facts)
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		_, deferred, err := s.RankBuildDeferred()
		if err != nil {
			t.Fatal(err)
		}
		if deferred != c.want {
			t.Errorf("%d facts, min %d: deferred = %v, want %v", c.facts, c.min, deferred, c.want)
		}
		if c.want {
			if more, err := s.IndexRanking(0); err != nil || more {
				t.Fatalf("IndexRanking = %v, %v", more, err)
			}
			if got := backlog(t, s); got != c.facts {
				t.Errorf("background indexed deferred facts: backlog %d, want %d", got, c.facts)
			}
			// A later open of the indexed store does not defer again.
			if ok, err := s.BuildRankIndex(context.Background(), nil); err != nil || !ok {
				t.Fatalf("BuildRankIndex = %v, %v", ok, err)
			}
			s.Close()
			if s, err = Open(dir); err != nil {
				t.Fatal(err)
			}
			if _, deferred, _ := s.RankBuildDeferred(); deferred {
				t.Error("reopened built store is deferred again")
			}
		}
		s.Close()
	}
}

// While the build is deferred, the background paths leave a backlog of
// arrivals (an import past its writes' budgets) to the build as well,
// rather than index it in small batches.
func TestRankBackfill_DeferredLeavesArrivals(t *testing.T) {
	saved := RankIndexWriteBudget
	RankIndexWriteBudget = time.Nanosecond
	t.Cleanup(func() { RankIndexWriteBudget = saved })
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	var facts []types.Fact
	for i := range 2000 {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("imp-%04d", i)), Source: types.SourceLLM, Timestamp: ts,
			Content: fmt.Sprintf("imported step %d touched file_%04d", i, i)})
	}
	if err := s.AddBatch(facts); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRankBuildDeferred(true); err != nil {
		t.Fatal(err)
	}
	before := backlog(t, s)
	if before == 0 {
		t.Fatal("the import left no backlog; the test needs one")
	}
	if s.rankBacklogged() {
		t.Error("rankBacklogged = true while deferred; a drain would be spawned")
	}
	s.Close()
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := backlog(t, s); got != before {
		t.Errorf("drain indexed deferred arrivals: backlog %d, want %d", got, before)
	}
}

// A build whose calibration batch was only a few arrivals, too few to
// measure a rate, calibrates again rather than run a full batch blind.
func TestBuildRankIndex_RecalibratesAfterFewArrivals(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	oldCal := RankCalibrateBatch
	RankCalibrateBatch = 100
	t.Cleanup(func() { RankCalibrateBatch = oldCal })
	saved := RankIndexWriteBudget
	t.Cleanup(func() { RankIndexWriteBudget = saved })
	dir := olderStore(t, 3000)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// A few arrivals left unindexed, as a write past its budget leaves.
	RankIndexWriteBudget = time.Nanosecond
	var facts []types.Fact
	for i := range rankIndexMinBatch + 4 {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("new-%03d", i)), Source: types.SourceLLM, Timestamp: time.Now(), Content: fmt.Sprintf("new fact %d", i)})
	}
	if err := s.AddBatch(facts); err != nil {
		t.Fatal(err)
	}
	var sizes []int
	last := 0
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, _ = s.BuildRankIndex(ctx, func(p RankBuildProgress) {
		if p.Stage != "ranking" {
			return
		}
		sizes = append(sizes, p.Done-last)
		last = p.Done
		if len(sizes) == 2 {
			cancel()
		}
	})
	if len(sizes) < 2 || sizes[0] >= rateSampleMin || sizes[1] > RankCalibrateBatch {
		t.Errorf("batch sizes = %v; want a few arrivals, then at most a calibration batch (%d)", sizes, RankCalibrateBatch)
	}
}

// In an unattended process (a server holding other people's stores) a
// large store that predates the index is not deferred, and a deferral a
// CLI recorded is ignored: the background paths index the old facts,
// since no one would run the build.
func TestRankIndex_UnattendedIndexesLargeOlderStore(t *testing.T) {
	old := RankAutoDeferMin
	RankAutoDeferMin = 200
	SetRankUnattended(true)
	t.Cleanup(func() { RankAutoDeferMin = old; SetRankUnattended(false) })

	dir := olderStore(t, 300)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, deferred, _ := s.RankBuildDeferred(); deferred {
		t.Error("unattended open deferred the build")
	}
	if more, err := s.IndexRanking(0); err != nil || more {
		t.Fatalf("IndexRanking = %v, %v", more, err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("unattended background left backlog %d, want 0", got)
	}
	s.Close()

	// A deferral recorded by a CLI that opened the store first.
	SetRankUnattended(false)
	dir = olderStore(t, 300)
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	if _, deferred, _ := s.RankBuildDeferred(); !deferred {
		t.Fatal("attended open did not defer; the test needs it")
	}
	SetRankUnattended(true)
	if !s.rankBacklogged() {
		t.Error("rankBacklogged = false unattended; no drain would be spawned")
	}
	if more, err := s.IndexRanking(0); err != nil || more {
		t.Fatalf("IndexRanking = %v, %v", more, err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("unattended background left a CLI-deferred backlog of %d", got)
	}
	s.Close()
}
