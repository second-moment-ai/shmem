package mcpserver

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// quietLLM generates, and its share evaluation nominates nothing.
type quietLLM struct{ *llm.MockLLM }

func (quietLLM) CanGenerate() bool               { return true }
func (quietLLM) Generate(string) (string, error) { return "[]", nil }

// testSweeper is a sweeper whose scans are counted, not run.
func testSweeper(scans *atomic.Int32) *sweeper {
	s := newSweeper()
	s.start.Do(func() {}) // no background loop: tests drive tick
	s.newLLM = func() llm.LLM { return quietLLM{} }
	s.scan = func(ws sharingWorkspace, l llm.LLM) (staging.ScanResult, error) {
		scans.Add(1)
		return staging.ScanWith(ws.Pub, l, time.Time{}, "")
	}
	return s
}

func TestSweeperScansDueAccounts(t *testing.T) {
	alice, bob := sharingAccounts(t)
	t.Setenv("SHMEM_SCAN_MIN_FACTS", "2")
	var scans atomic.Int32
	s := testSweeper(&scans)

	addTestFact(t, alice.Scope, "alice one", "alice")
	addTestFact(t, alice.Scope, "alice two", "alice")
	addTestFact(t, bob.Scope, "bob one", "bob")
	s.markDirty(alice.Scope)
	s.markDirty(bob.Scope)

	s.tick(time.Now())
	s.wg.Wait()
	if got := scans.Load(); got != 1 {
		t.Fatalf("scans = %d; want alice's only (bob is under the minimum)", got)
	}
	if staging.LastEval(alice.Root()).IsZero() {
		t.Error("alice's scan should have run on her root")
	}
	if s.busy(alice.Root()) {
		t.Error("alice's sweep should be done")
	}

	// Bob's lone fact is flushed once it has waited the backstop.
	s.tick(time.Now().Add(sweepBackstop))
	s.wg.Wait()
	if got := scans.Load(); got != 2 {
		t.Fatalf("scans = %d; want bob's flushed by the backstop", got)
	}
	s.mu.Lock()
	left := len(s.accounts)
	s.mu.Unlock()
	if left != 0 {
		t.Errorf("%d accounts still dirty; want none", left)
	}
}

func TestSweeperSkipsAccountsWithoutSharing(t *testing.T) {
	alice, _ := sharingAccounts(t)
	var scans atomic.Int32
	s := testSweeper(&scans)
	if err := staging.SetAccountSharing(alice.Root(), false); err != nil {
		t.Fatal(err)
	}
	s.markDirty(alice.Scope)
	s.tick(time.Now().Add(sweepBackstop))
	s.wg.Wait()
	if scans.Load() != 0 || len(s.accounts) != 0 {
		t.Fatal("an account that hasn't turned sharing on is never swept")
	}

	// Nor is a cross-user write (it lands in another account's root).
	cross := alice.Scope
	cross.CrossUser = true
	s.markDirty(cross)
	if len(s.accounts) != 0 {
		t.Fatal("a cross-user write marks no account")
	}
}

func TestShareUpdatesAreDeliveredOnce(t *testing.T) {
	alice, _ := sharingAccounts(t)
	ib, err := staging.Open(alice.Root())
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{Title: "worth sharing", SourceIDs: []string{"f1", "f2"}})
	ib.Close()

	// A write's response only counts: it may be a client's sync push.
	if w := draftNotice(alice.Scope, false); strings.Contains(w, "NOMINATIONS") || !strings.Contains(w, "1 share nomination pending") {
		t.Fatalf("write notice = %q; want only the pending count", w)
	}
	first := draftNotice(alice.Scope, true)
	if !strings.Contains(first, "NOMINATIONS") || !strings.Contains(first, "worth sharing") {
		t.Fatalf("first notice = %q; want the new nomination", first)
	}
	second := draftNotice(alice.Scope, true)
	if strings.Contains(second, "NOMINATIONS") || !strings.Contains(second, "1 share nomination pending") {
		t.Fatalf("second notice = %q; want only the pending count", second)
	}
}
