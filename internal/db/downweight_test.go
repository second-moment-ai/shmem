package db_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestRecallDownweightPromotesSubstantive verifies the read-time down-weighter
// floats a substantive fact above keyword-dense tool-capture noise that would
// otherwise dominate — the engineering-principles demo failure in miniature.
func TestRecallDownweightPromotesSubstantive(t *testing.T) {
	mdb := newTestDB(t)

	// One substantive statement about engineering principles.
	subID, err := mdb.Insert(
		"My core engineering principle: ship the simplest thing that works, then iterate.",
		types.SourceUser, time.Now(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Many tool captures that are keyword-dense on the query terms
	// ("engineering", "principle", "shmem ask") — exactly the noise that
	// out-ranks the real fact by raw keyword score.
	for i := 0; i < 40; i++ {
		mdb.Insert(
			fmt.Sprintf("[Bash] shmem ask \"what are my engineering principles\" run %d — engineering principle debug", i),
			types.SourceTool, time.Now(), nil)
	}

	q := "what do you know about my engineering principles"

	// Baseline: no down-weighting. The tool captures should dominate the top.
	base, err := mdb.Recall(q, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	baseTop := ""
	if len(base.Facts) > 0 {
		baseTop = base.Facts[0].Content
	}

	// With a down-weighter that demotes tool captures and self-answer echoes.
	dw := func(f types.Fact) float64 {
		if f.Source == types.SourceTool || strings.HasPrefix(f.Content, "[Bash]") {
			return 0.1
		}
		return 1.0
	}
	got, err := mdb.Recall(q, 5, 0, db.RecallOptions{Downweight: dw})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Facts) == 0 {
		t.Fatal("expected results")
	}

	// The substantive fact must now be the top result.
	if got.Facts[0].ID != subID {
		t.Fatalf("with down-weighting the substantive fact should rank #1;\n  got top: %q\n  baseline top was: %q",
			got.Facts[0].Content, baseTop)
	}
}
