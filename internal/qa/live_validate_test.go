package qa

import (
	"fmt"
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestLiveDemoDownweight validates the read-time down-weighter against a real
// corpus. Gated: set SHMEM_TEST_VALIDATE_DB to the MemoryDB dir (e.g. ~/.shmem/db)
// and SHMEM_TEST_VALIDATE_Q to the question. Prints the top facts with and without
// down-weighting and asserts the down-weighted top is a substantive fact.
//
// A store under your own root also needs SHMEM_TEST_INHERIT_ROOT=1: tests
// are otherwise refused the root they were started with.
//
//	SHMEM_TEST_INHERIT_ROOT=1 SHMEM_TEST_VALIDATE_DB=$HOME/.shmem/db \
//	SHMEM_TEST_VALIDATE_Q="what do you know about my engineering principles" \
//	  go test ./internal/qa/ -run TestLiveDemoDownweight -v
func TestLiveDemoDownweight(t *testing.T) {
	dbPath := os.Getenv("SHMEM_TEST_VALIDATE_DB")
	q := os.Getenv("SHMEM_TEST_VALIDATE_Q")
	if dbPath == "" || q == "" {
		t.Skip("set SHMEM_TEST_VALIDATE_DB and SHMEM_TEST_VALIDATE_Q (and SHMEM_TEST_INHERIT_ROOT=1 for a store under your own root) to run the live validation")
	}

	mdb, err := db.NewMemoryDB(dbPath, llm.NewMockLLM(), db.DefaultMemoryConfig())
	if err != nil {
		t.Fatalf("open live db: %v", err)
	}
	defer mdb.Close()

	qt := ClassifyQuestion(q)
	t.Logf("question type = %s", qt)

	show := func(label string, r types.RecallResult) {
		t.Logf("--- %s (top %d) ---", label, len(r.Facts))
		for i, f := range r.Facts {
			cls := classifyFactSignal(f)
			line := f.Content
			if len(line) > 90 {
				line = line[:90]
			}
			t.Logf("  %d. [%s/%v] %s", i+1, f.Source, cls, line)
		}
	}

	budget := maxFactsBase
	t.Logf("budget = %d", budget)

	// OLD regime: verdict clamped synthesis to 8, no down-weighting.
	base, err := mdb.Recall(q, 8, 0)
	if err != nil {
		t.Fatal(err)
	}
	show(fmt.Sprintf("OLD (cap=8, no down-weight): %q", q), base)

	// NEW regime: default budget + read-time down-weighting.
	dw := buildDownweight()
	if dw == nil {
		t.Fatal("down-weighter disabled")
	}
	got, err := mdb.Recall(q, budget, 0, db.RecallOptions{Downweight: dw})
	if err != nil {
		t.Fatal(err)
	}

	// Count signal mix in the retrieved set.
	var sub, tool, echo, boiler int
	for _, f := range got.Facts {
		switch classifyFactSignal(f) {
		case signalSubstantive:
			sub++
		case signalToolCapture:
			tool++
		case signalSelfAnswer:
			echo++
		case signalBoilerplate:
			boiler++
		}
	}
	t.Logf("NEW (cap=%d, down-weight): %d facts — substantive=%d tool=%d self-answer=%d boilerplate=%d",
		budget, len(got.Facts), sub, tool, echo, boiler)
	// Show the top of the new set for eyeballing.
	top := got
	if len(top.Facts) > 12 {
		top.Facts = top.Facts[:12]
	}
	show("NEW top-12", top)

	if len(got.Facts) == 0 {
		t.Fatal("no results")
	}
	// The retrieved set should be dominated by substantive facts now.
	if sub*2 < len(got.Facts) {
		t.Errorf("substantive facts (%d) should be a majority of %d retrieved", sub, len(got.Facts))
	}
}
