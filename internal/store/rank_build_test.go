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
		if got := rankBuildSize(c.perFact, RankBuildMaxBatch); got != c.want {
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

// While the user has turned the build off, nothing but an explicit build
// indexes the old facts: not a write, not IndexRanking, not the idle
// backfill, not a detached drain. New facts are still indexed as they
// arrive. The build then does them all and clears the marker.
func TestRankBuildNever_OnlyTheBuildIndexesOldFacts(t *testing.T) {
	setBuild(t, 100, 10, 0)
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, 10*time.Millisecond, 10*time.Millisecond)
	const old = 300
	dir := olderStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.SetRankBuildNever(true); err != nil {
		t.Fatal(err)
	}
	if never, err := s.RankBuildNever(); err != nil || !never {
		t.Fatalf("RankBuildNever = %v, %v; want never", never, err)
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
		t.Fatal("drain did not return while the build is turned off")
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
		t.Error("rankBacklogged with only old facts the user turned off left; a write would spawn a drain for nothing")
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
	if never, _ := s.RankBuildNever(); never {
		t.Error("never marker still set after the build")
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
// the background paths leave the old facts, as for a build turned off, and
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
	if never, _ := s.RankBuildNever(); never {
		t.Error("the predicate persisted a never marker")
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

// A store that predates the index, however large, is not deferred: a
// detached drain builds it in the build's large batches (they store a
// measured rate; idle batches don't), and clears a build_deferred row an
// earlier version left.
func TestRankIndex_OlderStoreBuiltInBackground(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	dir := olderStore(t, 3000)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.setStampRow(rankDeferredRow, true); err != nil {
		t.Fatal(err)
	}
	if !s.rankBacklogged() {
		t.Fatal("rankBacklogged = false; a write would spawn no drain")
	}
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if got := backlog(t, s); got != 0 {
		t.Errorf("backlog after the drain = %d, want 0", got)
	}
	if _, _, measured, _ := s.buildRates(); !measured {
		t.Error("no build rate stored: the drain indexed in idle batches, not the build's")
	}
	if _, set, _ := s.stampRow(rankDeferredRow); set {
		t.Error("build_deferred row still set after the background build")
	}
}

// The user's never leaves the old facts alone in the background, but not
// a backlog of new arrivals (an import past its writes' budgets): the
// drain builds those.
func TestRankBackfill_NeverStillIndexesArrivals(t *testing.T) {
	saved := RankIndexWriteBudget
	RankIndexWriteBudget = time.Nanosecond
	t.Cleanup(func() { RankIndexWriteBudget = saved })
	dir := olderStore(t, 50)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetRankBuildNever(true); err != nil {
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
	if backlog(t, s) <= 50 {
		t.Fatal("the import left no backlog; the test needs one")
	}
	s.Close()
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if s, err = Open(dir); err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if got := backlog(t, s); got != 50 {
		t.Errorf("backlog after the drain = %d, want the 50 old facts the user turned off", got)
	}
	if never, _ := s.RankBuildNever(); !never {
		t.Error("the background build cleared the user's never")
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

// At most RankBackgroundBuilds stores build at once in a process: a store
// whose backlog is due for the build waits while the slot is taken, and
// indexes nothing meanwhile. With none allowed, the old facts wait for an
// explicit build.
func TestRankBackfill_BuildSlotsLimitBuilds(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, 10*time.Millisecond, time.Minute)
	dir := olderStore(t, 1500)
	b := newTestBackfill(t, dir)
	b.step() // opens the store and sees the arrivals: nothing yet
	time.Sleep(5 * time.Millisecond)

	if !acquireRankBuildSlot() {
		t.Fatal("no free build slot at the start")
	}
	if d := b.step(); d != RankBuildRetry {
		t.Errorf("step with the slot taken waits %s, want RankBuildRetry", d)
	}
	if got := backlog(t, b.st); got != 1500 {
		t.Errorf("backlog with the slot taken = %d, want 1500", got)
	}
	releaseRankBuildSlot()
	b.step()
	if got := backlog(t, b.st); got != 0 {
		t.Errorf("backlog once the slot is free = %d, want 0", got)
	}

	SetRankBackgroundBuilds(0)
	t.Cleanup(func() { SetRankBackgroundBuilds(1) })
	dir = olderStore(t, 1500)
	b = newTestBackfill(t, dir)
	for range 5 {
		time.Sleep(5 * time.Millisecond)
		b.step()
	}
	if got := backlog(t, b.st); got != 1500 {
		t.Errorf("backlog with background builds off = %d, want the 1500 old facts left", got)
	}
}

// The idle backfill leaves the facts to a build in another process
// (shmem admin index-build, a drain) that holds the drain lock, rather
// than build alongside it or slip idle batches into its pauses.
func TestRankBackfill_LeavesFactsToAnotherBuild(t *testing.T) {
	setBuild(t, 1000, 10, 0)
	setBackfillTimes(t, time.Millisecond, 5*time.Millisecond, 5*time.Millisecond, 25*time.Millisecond, 10*time.Millisecond, time.Minute)
	for _, n := range []int{1500, 200} { // due for the build, and not
		dir := olderStore(t, n)
		release := lockRankBackfill(filepath.Join(dir, rankBackfillLock))
		if release == nil {
			t.Fatal("drain lock unexpectedly held")
		}
		b := newTestBackfill(t, dir)
		b.step()
		time.Sleep(5 * time.Millisecond)
		if d := b.step(); d != RankBuildRetry {
			t.Errorf("%d facts: step while another process builds waits %s, want RankBuildRetry", n, d)
		}
		if got := backlog(t, b.st); got != n {
			t.Errorf("%d facts: backlog while another process builds = %d, want %d", n, got, n)
		}
		release()
		for range 50 {
			if backlog(t, b.st) == 0 {
				break
			}
			time.Sleep(time.Millisecond)
			b.step()
		}
		if got := backlog(t, b.st); got != 0 {
			t.Errorf("%d facts: backlog once the lock is free = %d, want 0", n, got)
		}
	}
}

// sessionPendingStore returns the directory of a store from before both
// session tracking and the ranking index, with n old facts, opened once
// so that its session backfill is pending with most of the store left
// and RankBuildMinBacklog lowered to fit.
func sessionPendingStore(t *testing.T, n int) string {
	t.Helper()
	setBuild(t, 1000, 10, 0)
	pace(t, 10, 0, 0) // an open backfills one batch of 10 rowids
	saved := RankBuildMinBacklog
	RankBuildMinBacklog = 50
	t.Cleanup(func() { RankBuildMinBacklog = saved })
	dir := olderStore(t, n)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	dropFactSession(t, s)
	s.Close()
	return dir
}

// checkSessionDrain checks that with old facts left out of the ranking
// index (optOut sets that up on the open store), a write still asks for a
// drain while session tracking is unfinished, and the drain finishes it
// without indexing the old facts for ranking.
func checkSessionDrain(t *testing.T, optOut func(*FactStore)) {
	t.Helper()
	const old = 200
	var calls []string
	setSpawner(t, func(dir string) { calls = append(calls, dir) }, time.Hour)
	dir := sessionPendingStore(t, old)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	optOut(s)
	if left, _ := s.SessionBackfillLeft(); left < RankBuildMinBacklog {
		t.Fatalf("session backfill left %d, want at least %d", left, RankBuildMinBacklog)
	}
	if err := s.Add(types.Fact{ID: "new-1", Source: types.SourceLLM, Timestamp: time.Now(), Content: "fresh fact about new_ident"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 {
		t.Fatalf("spawn requests after a write = %v, want one for the session backfill", calls)
	}
	if err := DrainRankBackfill(dir); err != nil {
		t.Fatal(err)
	}
	if left, err := s.SessionBackfillLeft(); err != nil || left != 0 {
		t.Errorf("session backfill left after the drain = %d, %v; want 0", left, err)
	}
	if got := backlog(t, s); got != old {
		t.Errorf("ranking backlog after the drain = %d, want the %d old facts left", got, old)
	}
	if s.rankBacklogged() {
		t.Error("rankBacklogged once session tracking is done; a write would spawn a drain for nothing")
	}
}

// With both ranking stages off, the drain still finishes session tracking.
func TestRankBackfill_SessionDrainWithRankingOff(t *testing.T) {
	SetRankIndexWanted(func() bool { return false })
	t.Cleanup(func() { SetRankIndexWanted(nil) })
	checkSessionDrain(t, func(*FactStore) {})
}

// With the user's never, the drain still finishes session tracking.
func TestRankBackfill_SessionDrainWithNever(t *testing.T) {
	checkSessionDrain(t, func(s *FactStore) {
		if err := s.SetRankBuildNever(true); err != nil {
			t.Fatal(err)
		}
	})
}
