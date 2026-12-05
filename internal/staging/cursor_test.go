package staging

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func insertAt(t *testing.T, dbPath, content string, ts time.Time) types.FactID {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser, Timestamp: ts})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	return id
}

// A scan's window is what arrived since the last scan: a fact stamped
// before that scan but received after it (queued offline, pushed later)
// is evaluated, and an old backlog is not.
func TestScanWindowIsByArrival(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}

	insertAt(t, dbPath, "first session", time.Now().Add(-time.Hour))
	res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 {
		t.Fatalf("first scan: evaluated %d, %v; want 1", res.Evaluated, err)
	}

	// Arrives after the scan, stamped two hours before it.
	insertAt(t, dbPath, "captured offline", time.Now().Add(-2*time.Hour))
	// A backlog from long ago, arriving now.
	insertAt(t, dbPath, "imported history", time.Now().Add(-60*24*time.Hour))
	res, err = Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 {
		t.Fatalf("second scan: evaluated %d, %v; want only the late arrival", res.Evaluated, err)
	}

	res, err = Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 0 {
		t.Fatalf("third scan: evaluated %d, %v; want nothing new", res.Evaluated, err)
	}
}

// A state file from before the arrival cursor resumes by fact time.
func TestScanWindowResumesLegacyState(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	insertAt(t, dbPath, "before the last scan", time.Now().Add(-3*time.Hour))
	insertAt(t, dbPath, "after the last scan", time.Now().Add(-time.Hour))
	if err := saveScanState(root, refreshState{LastEval: time.Now().Add(-2 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	res, err := Scan(root, dbPath, scanLLM{nomination: `[]`}, time.Time{}, "", "dan", "test")
	if err != nil || res.Evaluated != 1 {
		t.Fatalf("evaluated %d, %v; want the one fact after the legacy cursor", res.Evaluated, err)
	}
	if loadScanState(root).Seq == 0 {
		t.Error("the scan should record the arrival cursor")
	}
}

func TestScanDueFlushWaivesTheMinimum(t *testing.T) {
	root, dbPath := scanEnv(t)
	t.Setenv("SHMEM_SCAN_MIN_FACTS", "5")
	insertAt(t, dbPath, "one fact", time.Now())
	if ScanDue(root, dbPath, "dan", false) {
		t.Error("one fact is under the minimum")
	}
	if !ScanDue(root, dbPath, "dan", true) {
		t.Error("a flush is due with any new fact")
	}
	skipArrived(root, dbPath)
	t.Setenv("SHMEM_SCAN_COOLDOWN", "0s")
	if ScanDue(root, dbPath, "dan", true) {
		t.Error("nothing new after the cursor moved past it")
	}
}

// A fact that takes the rowid of a deleted newest row is still read.
func TestScanWindowSurvivesRowidReuse(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}
	insertAt(t, dbPath, "kept", time.Now())
	newest := insertAt(t, dbPath, "deleted later", time.Now())
	if res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test"); err != nil || res.Evaluated != 2 {
		t.Fatalf("first scan: %d, %v", res.Evaluated, err)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	memDB.Delete(newest)
	memDB.Save()
	memDB.Close()
	time.Sleep(1100 * time.Millisecond) // created_at has whole seconds
	insertAt(t, dbPath, "reuses the rowid", time.Now())
	if res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test"); err != nil || res.Evaluated != 1 {
		t.Fatalf("second scan: evaluated %d, %v; want the fact on the reused rowid", res.Evaluated, err)
	}
}

// A window larger than one evaluator prompt holds stops at the last fact
// the prompt holds: the rest lead the next scan, which is due at once,
// so every fact is evaluated exactly once.
func TestScanWindowStopsAtTheEvaluatorBudget(t *testing.T) {
	root, dbPath := scanEnv(t)
	t.Setenv("SHMEM_SCAN_MIN_FACTS", "1000")
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}
	const n = 150
	long := strings.Repeat("tool output ", 300) // clipped to the per-fact cap
	for i := 0; i < n; i++ {
		insertAt(t, dbPath, fmt.Sprintf("%d %s", i, long), time.Now().Add(-time.Hour))
	}

	total, passes := 0, 0
	for {
		res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		passes++
		total += res.Evaluated
		if !res.More {
			break
		}
		if res.Evaluated >= n {
			t.Fatalf("pass %d evaluated %d; want the window cut at the prompt budget", passes, res.Evaluated)
		}
		if !ScanDue(root, dbPath, "dan", false) {
			t.Fatalf("pass %d left a backlog; want the next scan due at once", passes)
		}
		if passes > 10 {
			t.Fatal("the backlog never drains")
		}
	}
	if passes < 2 || total != n {
		t.Fatalf("%d passes evaluated %d facts; want %d over several passes", passes, total, n)
	}
	if loadScanState(root).Backlog {
		t.Error("a drained backlog should clear")
	}
	if !InCooldown(root) {
		t.Error("the cooldown should apply once the backlog is drained")
	}
}

func TestEvaluatorFitStaysWithinTheBudget(t *testing.T) {
	long := types.Fact{Content: strings.Repeat("x", 3*evaluatorBudget)}
	facts := make([]types.Fact, 200)
	for i := range facts {
		facts[i] = long
	}
	n := evaluatorFit(facts)
	if n == 0 || n == len(facts) || len(formatNumberedFacts(facts[:n])) > evaluatorBudget {
		t.Fatalf("fit = %d of %d; want a prefix within the budget", n, len(facts))
	}
	if got := evaluatorFit(facts[:1]); got != 1 {
		t.Fatalf("fit = %d; want a lone fact kept", got)
	}
}

// A window cut among rows read again for their receipt time (reused
// rowids, below the cursor) leaves the rest readable by the next scan.
func TestBudgetCutAmongReusedRowids(t *testing.T) {
	root, dbPath := scanEnv(t)
	t.Setenv("SHMEM_SCAN_MIN_FACTS", "1000")
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[]`}
	long := strings.Repeat("tool output ", 300)
	const n = 150
	insertAt(t, dbPath, "kept", time.Now())
	var ids []types.FactID
	for i := 0; i < n; i++ {
		ids = append(ids, insertAt(t, dbPath, fmt.Sprintf("old %d %s", i, long), time.Now()))
	}
	drain := func() int {
		total := 0
		for pass := 0; pass < 20; pass++ {
			res, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test")
			if err != nil {
				t.Fatal(err)
			}
			total += res.Evaluated
			if !res.More {
				return total
			}
		}
		t.Fatal("the backlog never drains")
		return 0
	}
	if got := drain(); got != n+1 {
		t.Fatalf("first drain evaluated %d; want %d", got, n+1)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range ids {
		memDB.Delete(id)
	}
	memDB.Save()
	memDB.Close()
	time.Sleep(1100 * time.Millisecond) // created_at has whole seconds
	for i := 0; i < n; i++ {
		insertAt(t, dbPath, fmt.Sprintf("new %d %s", i, long), time.Now())
	}
	if got := drain(); got < n {
		t.Fatalf("second drain evaluated %d; want all %d facts on reused rowids", got, n)
	}
}

// A window of nothing but derived rows (a share burst's stand-ins and
// share events) is still due: the scan moves the cursor past it. Probing
// only the user's own facts left an account whose next scanWindow rows
// were all derived never due again, with its own work stuck behind them.
// The stall here outlasts lateGrace: draining it must still reach facts
// stamped before the first drain window's lateGrace floor.
func TestScanDuePastAWindowOfDerivedRows(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	if err := saveScanState(root, refreshState{LastEval: time.Now().Add(-14 * 24 * time.Hour), ByArrival: true}); err != nil {
		t.Fatal(err)
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().Add(-10 * 24 * time.Hour)
	for i := 0; i < scanWindow; i++ {
		meta := map[string]string{"redacted_by": "share"}
		if i%100 == 0 {
			meta = map[string]string{"kind": "share-event"}
		}
		if _, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: fmt.Sprintf("stand-in %d", i),
			Source: types.SourceLLM, Timestamp: at, Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Save()
	memDB.Close()
	const own = 20
	for i := 0; i < own; i++ {
		insertAt(t, dbPath, fmt.Sprintf("session work %d", i), at)
	}

	if !ScanDue(root, dbPath, "dan", false) {
		t.Fatal("a full window of derived rows must be due, or the cursor never moves")
	}
	total := 0
	for pass := 0; ; pass++ {
		if pass > 5 {
			t.Fatal("scans never drained the backlog")
		}
		res, err := Scan(root, dbPath, scanLLM{nomination: `[]`}, time.Time{}, "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		total += res.Evaluated
		if !res.More {
			break
		}
		if !ScanDue(root, dbPath, "dan", false) {
			t.Fatal("a backlog must stay due")
		}
	}
	if total != own {
		t.Errorf("evaluated %d facts, want the %d behind the derived rows", total, own)
	}
}
