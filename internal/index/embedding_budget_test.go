package index

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// slowEmbedder embeds like countingEmbedder, sleeping per call.
type slowEmbedder struct {
	countingEmbedder
	delay time.Duration
}

func (s *slowEmbedder) Embed(texts []string) ([][]float32, error) {
	time.Sleep(s.delay)
	return s.countingEmbedder.Embed(texts)
}

// notReadyEmbedder plays a model that is still downloading.
type notReadyEmbedder struct{ ready bool }

func (n *notReadyEmbedder) ModelID() string { return "counting" }
func (n *notReadyEmbedder) Embed(texts []string) ([][]float32, error) {
	if !n.ready {
		return nil, fmt.Errorf("%w: test", llm.ErrModelNotReady)
	}
	return (&countingEmbedder{}).Embed(texts)
}

func manyFacts(n int) []types.Fact {
	var facts []types.Fact
	for i := range n {
		facts = append(facts, makeEmbFact(fmt.Sprintf("f%04d", i), fmt.Sprintf("note %d", i)))
	}
	return facts
}

// A budgeted pass stops between batches once its budget is spent, keeps
// what it embedded, and leaves the index stale so the next read continues.
func TestEmbeddingIndex_BudgetSpreadsBacklogOverPasses(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(5 * embedBatchSize)...)
	emb := &slowEmbedder{delay: 20 * time.Millisecond}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Millisecond)

	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if !e.IsBuilt() {
		t.Fatal("a budgeted build must still mark the index built, so recall can search what is stored")
	}
	if got := len(vs.data["counting"]); got != budgetBatchSize {
		t.Fatalf("first pass stored %d vectors, want one budgeted batch (%d)", got, budgetBatchSize)
	}
	if !e.NeedsRefresh() {
		t.Fatal("an unfinished pass must leave the index stale so the next read continues")
	}
	for i := 0; i < 100 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := len(vs.data["counting"]); got != 5*embedBatchSize {
		t.Fatalf("after refreshes the store holds %d vectors, want all %d", got, 5*embedBatchSize)
	}
	if e.NeedsRefresh() {
		t.Error("a finished backlog should not leave the index stale")
	}
}

// A model that is still downloading leaves recall keyword-only, with no
// error, and the index picks the backlog up once it arrives.
func TestEmbeddingIndex_ModelNotReadyCatchesUpLater(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(3)...)
	emb := &notReadyEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Second)

	if err := e.BuildFrom(nil); err != nil {
		t.Fatalf("BuildFrom() = %v; a missing model must not fail the read", err)
	}
	if got := e.Query("note", 5); got != nil {
		t.Fatalf("Query() = %v with no model, want nil (keyword-only)", got)
	}
	if !e.stale.Load() {
		t.Fatal("index must retry once the model arrives")
	}
	if e.NeedsRefresh() {
		t.Fatal("a missing model must hold off the next pass, not cost every read a retry")
	}

	emb.ready = true
	e.Refresh()
	if got := len(vs.data["counting"]); got != 3 {
		t.Fatalf("after the model arrived the store holds %d vectors, want 3", got)
	}
	if got := e.Query("note", 5); len(got) == 0 {
		t.Fatal("Query() found nothing after catching up")
	}
}

// A budgeted pass does not wait for another process's backfill.
func TestEmbeddingIndex_BudgetedPassSkipsWhenLockHeld(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(10)...)
	lock := filepath.Join(t.TempDir(), "embed.lock")
	holder := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	holder.SetBuildLock(lock)
	release, _ := tryLockBuild(holder.lockPath)
	if release == nil {
		t.Fatal("could not take the build lock")
	}

	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetBuildLock(lock)
	e.SetPassBudget(time.Second)
	done := make(chan struct{})
	go func() {
		_ = e.BuildFrom(nil)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		release()
		t.Fatal("budgeted build waited on a held build lock")
	}
	if emb.embedded != 0 {
		t.Errorf("embedded %d facts while another process held the lock", emb.embedded)
	}
	if !e.NeedsRefresh() {
		t.Error("a skipped pass must leave the index stale")
	}
	release()
	e.Refresh()
	if emb.embedded != 10 {
		t.Errorf("after the lock was released, embedded %d, want 10", emb.embedded)
	}
}

// Backfill embeds the whole backlog in one call, ignoring the budget, and
// reports progress.
func TestEmbeddingIndex_BackfillEmbedsEverything(t *testing.T) {
	n := 3*embedBatchSize + 7
	vs := newFakeVectorStore(manyFacts(n)...)
	e := NewPersistentEmbeddingIndex(&slowEmbedder{delay: 5 * time.Millisecond}, vs)
	e.SetPassBudget(time.Nanosecond)

	missing, err := e.Missing()
	if err != nil || missing != n {
		t.Fatalf("Missing() = %d, %v; want %d", missing, err, n)
	}
	var calls, last int
	got, err := e.Backfill(func(done, total int) {
		calls++
		last = done
		if total != n {
			t.Errorf("progress total = %d, want %d", total, n)
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != n || last != n || calls != 4 {
		t.Errorf("Backfill() = %d (progress calls %d, last %d), want %d over 4 batches", got, calls, last, n)
	}
	if missing, _ := e.Missing(); missing != 0 {
		t.Errorf("Missing() = %d after backfill, want 0", missing)
	}
}

// A store whose lock file can't be created (a read-only store directory)
// still gets embedded by a budgeted pass, without coordination.
func TestEmbeddingIndex_BudgetedPassEmbedsWhenLockUnavailable(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(10)...)
	emb := &countingEmbedder{}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetBuildLock(filepath.Join(t.TempDir(), "no-such-dir", "\x00bad", "embed.lock"))
	e.SetPassBudget(time.Second)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if emb.embedded != 10 {
		t.Errorf("embedded %d facts with the lock unavailable, want 10", emb.embedded)
	}
}

// When the store won't save vectors, they are kept in memory, and later
// budgeted passes move on to the facts not embedded yet instead of
// embedding the same first ones again.
func TestEmbeddingIndex_MemoryOnlyVectorsAreNotReembedded(t *testing.T) {
	n := 5 * budgetBatchSize
	vs := newFakeVectorStore(manyFacts(n)...)
	vs.readOnly = true
	emb := &slowEmbedder{delay: 20 * time.Millisecond}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Millisecond)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := e.Len(); got != n {
		t.Errorf("index holds %d vectors, want all %d", got, n)
	}
	if emb.embedded != n {
		t.Errorf("embedded %d texts for %d facts; memory-held facts were embedded again", emb.embedded, n)
	}
}

// slowPerItemEmbedder rejects every batch call, so embedFacts falls back to one
// call per fact, each slow.
type slowPerItemEmbedder struct {
	countingEmbedder
	delay time.Duration
}

func (s *slowPerItemEmbedder) Embed(texts []string) ([][]float32, error) {
	if len(texts) > 1 {
		return nil, fmt.Errorf("batch rejected")
	}
	time.Sleep(s.delay)
	return s.countingEmbedder.Embed(texts)
}

// The per-fact retries after a failed batch respect the budget too.
func TestEmbeddingIndex_BudgetHoldsInPerItemRetry(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(budgetBatchSize)...)
	emb := &slowPerItemEmbedder{delay: 10 * time.Millisecond}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(30 * time.Millisecond)
	start := time.Now()
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 150*time.Millisecond {
		t.Errorf("budgeted pass took %v with a 30ms budget", d)
	}
	if !e.NeedsRefresh() {
		t.Error("a pass cut short in its retries must leave the index stale")
	}
	for i := 0; i < 50 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := len(vs.data["counting"]); got != budgetBatchSize {
		t.Errorf("store holds %d vectors after refreshes, want %d", got, budgetBatchSize)
	}
}

// slowFailingBatchEmbedder rejects batches slowly and embeds single facts,
// as an API that times out on a large request would.
type slowFailingBatchEmbedder struct {
	countingEmbedder
	delay time.Duration
}

func (s *slowFailingBatchEmbedder) Embed(texts []string) ([][]float32, error) {
	if len(texts) > 1 {
		time.Sleep(s.delay)
		return nil, fmt.Errorf("request timed out")
	}
	return s.countingEmbedder.Embed(texts)
}

// A failing batch that alone outlasts the budget still lets one per-fact
// retry run, so each pass embeds something instead of repeating forever.
func TestEmbeddingIndex_SlowFailingBatchStillProgresses(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(3)...)
	emb := &slowFailingBatchEmbedder{delay: 20 * time.Millisecond}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Millisecond)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 10 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := len(vs.data["counting"]); got != 3 {
		t.Errorf("store holds %d vectors, want 3", got)
	}
}

// backdateFails moves every recorded failure past the hold-off window.
func backdateFails(e *EmbeddingIndex) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, f := range e.fails {
		f.last = time.Now().Add(-factFailHoldoff - time.Minute)
		e.fails[id] = f
	}
}

// pass runs one pass the way a reopened store triggers it.
func runPass(e *EmbeddingIndex, vs VectorStore) {
	e.Rebind(vs)
	e.Refresh()
}

// A fact the embedder can't take is left out after failing factFailLimit
// passes, and a pass once the hold-off has passed embeds it if the
// embedder now can.
func TestEmbeddingIndex_BadFactHeldOffThenRetried(t *testing.T) {
	facts := manyFacts(3)
	facts[0].Content = strings.Repeat("x", 50)
	vs := newFakeVectorStore(facts...)
	emb := &countingEmbedder{maxLen: 20}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Second)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for range factFailLimit - 1 {
		runPass(e, vs)
	}
	if got := e.fails[facts[0].ID].n; got != factFailLimit {
		t.Fatalf("bad fact failed %d passes, want %d", got, factFailLimit)
	}
	before := emb.embedded
	runPass(e, vs) // held off: nothing to embed
	if emb.embedded != before {
		t.Errorf("a held-off fact was embedded again")
	}
	if got := len(vs.data["counting"]); got != 2 {
		t.Errorf("store holds %d vectors, want the 2 good facts", got)
	}

	emb.maxLen = 0 // the embedder can take it now
	backdateFails(e)
	runPass(e, vs)
	if got := len(vs.data["counting"]); got != 3 {
		t.Errorf("after the hold-off, store holds %d vectors, want 3", got)
	}
	if _, ok := e.fails[facts[0].ID]; ok {
		t.Error("an embedded fact kept its failure count")
	}
}

// downEmbedder answers the dimension probe and fails everything else
// while down.
type downEmbedder struct {
	countingEmbedder
	down bool
}

func (o *downEmbedder) Embed(texts []string) ([][]float32, error) {
	if o.down && !(len(texts) == 1 && texts[0] == dimensionProbe) {
		return nil, fmt.Errorf("429 too many requests")
	}
	return o.countingEmbedder.Embed(texts)
}

// An outage long enough to hold every fact off must not drop the backlog:
// once the embedder recovers and the hold-off passes, every fact embeds.
func TestEmbeddingIndex_OutageDoesNotDropBacklog(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(5)...)
	emb := &downEmbedder{down: true}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Second)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for range factFailLimit + 1 {
		runPass(e, vs)
	}
	emb.down = false
	backdateFails(e)
	for range 3 {
		runPass(e, vs)
	}
	if got := len(vs.data["counting"]); got != 5 {
		t.Errorf("after the outage, store holds %d of 5 vectors", got)
	}
}

// Failures further apart than the hold-off don't add up.
func TestEmbeddingIndex_OldFailuresReset(t *testing.T) {
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, newFakeVectorStore())
	id := types.FactID("f")
	now := time.Now()
	for k := range factFailLimit {
		e.noteResults(nil, []types.FactID{id}, now.Add(time.Duration(k)*2*factFailHoldoff))
	}
	if got := e.fails[id].n; got != 1 {
		t.Errorf("failure count = %d after failures far apart, want 1", got)
	}
}

// A passing error on single facts (a rate limit) counts once per pass, so
// the fact is embedded by a later pass rather than given up on.
func TestEmbeddingIndex_TransientFailureIsRetried(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(3)...)
	emb := &flakyEmbedder{failFirst: 1}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Second)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	e.stale.Store(true)
	e.Refresh()
	if got := len(vs.data["counting"]); got != 3 {
		t.Errorf("store holds %d vectors, want 3 after the next pass", got)
	}
}

// flakyEmbedder rejects batches, and the first failFirst single-fact calls.
type flakyEmbedder struct {
	countingEmbedder
	failFirst int
}

func (f *flakyEmbedder) Embed(texts []string) ([][]float32, error) {
	if len(texts) == 1 && texts[0] != dimensionProbe && f.failFirst > 0 {
		f.failFirst--
		return nil, fmt.Errorf("429 too many requests")
	}
	if len(texts) > 1 {
		return nil, fmt.Errorf("batch rejected")
	}
	return f.countingEmbedder.Embed(texts)
}

// The first fact of a slow, failing batch is the one the embedder rejects:
// passes still move on, once it has failed factFailLimit times.
func TestEmbeddingIndex_SlowBatchWithBadFirstFactProgresses(t *testing.T) {
	facts := manyFacts(3)
	facts[0].Content = strings.Repeat("x", 50)
	vs := newFakeVectorStore(facts...)
	emb := &slowFailingBatchEmbedder{delay: 20 * time.Millisecond}
	emb.maxLen = 20
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Millisecond)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := len(vs.data["counting"]); got != 2 {
		t.Errorf("store holds %d vectors, want the 2 good facts", got)
	}
	if e.NeedsRefresh() {
		t.Error("index still stale after the good facts were embedded")
	}
}

// A writable store whose saves keep failing (a full disk) holds vectors in
// memory, and each pass moves on to facts it hasn't embedded.
func TestEmbeddingIndex_PersistentSaveFailureStillProgresses(t *testing.T) {
	n := 100
	vs := newFakeVectorStore(manyFacts(n)...)
	vs.saveFails = 1 << 30
	emb := &slowEmbedder{delay: 5 * time.Millisecond}
	e := NewPersistentEmbeddingIndex(emb, vs)
	e.SetPassBudget(time.Millisecond)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 20 && e.NeedsRefresh(); i++ {
		e.Refresh()
	}
	if got := e.Len(); got != n {
		t.Errorf("index holds %d vectors, want all %d", got, n)
	}
	if emb.embedded != n {
		t.Errorf("embedded %d texts for %d facts; facts were embedded again", emb.embedded, n)
	}
}

// One failed save on a writable store keeps those vectors in memory only
// until the next pass saves them.
func TestEmbeddingIndex_TransientSaveFailureIsSavedLater(t *testing.T) {
	vs := newFakeVectorStore(manyFacts(5)...)
	vs.saveFails = 1
	e := NewPersistentEmbeddingIndex(&countingEmbedder{}, vs)
	e.SetPassBudget(time.Second)
	if err := e.BuildFrom(nil); err != nil {
		t.Fatal(err)
	}
	e.stale.Store(true)
	e.Refresh()
	if got := len(vs.data["counting"]); got != 5 {
		t.Errorf("store holds %d vectors after the next pass, want 5", got)
	}
	if got := len(e.mem.ids); got != 0 {
		t.Errorf("%d vectors still held only in memory", got)
	}
}
