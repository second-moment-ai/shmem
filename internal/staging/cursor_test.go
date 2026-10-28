package staging

import (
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
