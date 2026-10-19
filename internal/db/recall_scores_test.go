package db_test

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Scores must line up with Facts index for index, or a trace that reports
// "this fact scored X" attributes the wrong number to the wrong fact -- worse
// than reporting nothing, because it looks authoritative.
func TestRecallScoresAlignWithFacts(t *testing.T) {
	mdb := newTestDB(t)

	for _, content := range []string{
		"the deployment schedule moved to Thursday",
		"we picked Postgres over MySQL for the ledger",
		"standup is at 9:15 now",
		"the ledger migration is blocked on the schema review",
		"lunch was good",
	} {
		if _, err := mdb.Insert(content, types.SourceUser, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}

	res, err := mdb.Recall("ledger migration schema", 3, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 {
		t.Fatal("no facts recalled")
	}
	if res.Scores == nil {
		t.Fatal("Scores is nil; the ranking path must report its scores")
	}
	if len(res.Scores) != len(res.Facts) {
		t.Fatalf("len(Scores)=%d, len(Facts)=%d — they must be 1:1",
			len(res.Scores), len(res.Facts))
	}

	// Facts come back best-first, so scores must be non-increasing.
	for i := 1; i < len(res.Scores); i++ {
		if res.Scores[i] > res.Scores[i-1] {
			t.Errorf("scores not ordered best-first: [%d]=%v > [%d]=%v",
				i, res.Scores[i], i-1, res.Scores[i-1])
		}
	}
}

// The token-budgeted branch is a separate selection path and must report
// scores too; it was the branch where they already existed internally.
func TestRecallScoresPresentUnderTokenBudget(t *testing.T) {
	mdb := newTestDB(t)

	for _, content := range []string{
		"the deployment schedule moved to Thursday",
		"we picked Postgres over MySQL for the ledger",
		"the ledger migration is blocked on the schema review",
	} {
		if _, err := mdb.Insert(content, types.SourceUser, time.Now(), nil); err != nil {
			t.Fatal(err)
		}
	}

	res, err := mdb.Recall("ledger", 10, 2000)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Facts) == 0 {
		t.Fatal("no facts recalled")
	}
	if len(res.Scores) != len(res.Facts) {
		t.Fatalf("len(Scores)=%d, len(Facts)=%d under a token budget",
			len(res.Scores), len(res.Facts))
	}
}
