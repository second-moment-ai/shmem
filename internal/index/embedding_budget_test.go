package index

import (
	"fmt"
	"path/filepath"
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
	if got := len(vs.data["counting"]); got != embedBatchSize {
		t.Fatalf("first pass stored %d vectors, want one batch (%d)", got, embedBatchSize)
	}
	if !e.NeedsRefresh() {
		t.Fatal("an unfinished pass must leave the index stale so the next read continues")
	}
	for i := 0; i < 10 && e.NeedsRefresh(); i++ {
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
	if !e.NeedsRefresh() {
		t.Fatal("index must retry once the model arrives")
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
	release := tryLockBuild(holder.lockPath)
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
