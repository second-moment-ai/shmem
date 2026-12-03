package db

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestRecencyLift(t *testing.T) {
	day := 24 * time.Hour
	for _, c := range []struct {
		age, half time.Duration
		want      float64
	}{
		{0, day, 2},
		{day, day, 1.5},
		{2 * day, day, 1.25},
		{-time.Hour, day, 2},
		{day, 0, 1},
	} {
		if got := RecencyLift(c.age, c.half); math.Abs(got-c.want) > 1e-12 {
			t.Errorf("RecencyLift(%v, %v) = %v, want %v", c.age, c.half, got, c.want)
		}
	}
	if got := RecencyLift(100*day, day); got < 1 || got > 1+1e-12 {
		t.Errorf("an old fact's lift = %v, want 1 to rounding", got)
	}
	if got := WeightedRecencyLift(day, day, 0.5); math.Abs(got-1.25) > 1e-12 {
		t.Errorf("WeightedRecencyLift(day, day, 0.5) = %v, want 1.25", got)
	}
}

// The lift reorders matched facts by age and leaves the full-scan floor's
// padding below them.
func TestRecallRecencyLift(t *testing.T) {
	memDB, err := Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	for _, f := range []types.Fact{
		// Same text, so the same keyword score; ties break by id.
		{ID: "a-old", Content: "parquet writer flush fix", Source: types.SourceLLM, Timestamp: now.Add(-30 * 24 * time.Hour)},
		{ID: "b-new", Content: "parquet writer flush fix", Source: types.SourceLLM, Timestamp: now.Add(-time.Hour)},
		// Unmatched and newest: padded in by the full-scan floor.
		{ID: "c-pad", Content: "lunch order for friday", Source: types.SourceLLM, Timestamp: now},
	} {
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(x *RecallExperiment) []types.FactID {
		res, err := memDB.Recall("parquet flush", 10, 0, RecallOptions{Experiment: x})
		if err != nil {
			t.Fatal(err)
		}
		var out []types.FactID
		for _, f := range res.Facts {
			out = append(out, f.ID)
		}
		return out
	}
	base := ids(nil)
	if !slices.Equal(base, []types.FactID{"a-old", "b-new", "c-pad"}) {
		t.Fatalf("baseline order %v", base)
	}
	if got := ids(&RecallExperiment{}); !slices.Equal(got, base) {
		t.Fatalf("zero experiment order %v", got)
	}
	lifted := ids(&RecallExperiment{RecencyHalfLife: 24 * time.Hour, RecencyNow: now})
	if !slices.Equal(lifted, []types.FactID{"b-new", "a-old", "c-pad"}) {
		t.Fatalf("lifted order %v", lifted)
	}
}
