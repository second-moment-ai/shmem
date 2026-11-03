package qa

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A question with a time phrase recalls through the time window first. With
// NoTimeFilter the window is ignored, so a fact outside it is reachable and
// Result.TimeFiltered reports which recall answered.
func TestAsk_NoTimeFilterSkipsWindowedRecall(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "old", Content: "the parquet export was moved to the nightly job", Source: types.SourceUser,
			Timestamp: now.AddDate(0, -3, 0), Metadata: map[string]string{}},
		{ID: "new", Content: "the parquet export is still slow", Source: types.SourceUser,
			Timestamp: now.Add(-2 * 24 * time.Hour), Metadata: map[string]string{}},
	}
	q := "what did we decide about the parquet export this week?"

	p, _ := newTestPipeline(t, facts, "Answer: the nightly job")
	res, err := p.Ask(q, 10, nil, AskOptions{Now: now})
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !res.TimeFiltered {
		t.Fatalf("expected the time-filtered recall to answer; got TimeFiltered=false with facts %v", res.FactIDs)
	}
	for _, id := range res.FactIDs {
		if id == "old" {
			t.Fatalf("time-filtered recall returned a fact outside the window: %v", res.FactIDs)
		}
	}

	res, err = p.Ask(q, 10, nil, AskOptions{Now: now, NoTimeFilter: true})
	if err != nil {
		t.Fatalf("Ask (NoTimeFilter): %v", err)
	}
	if res.TimeFiltered {
		t.Fatalf("NoTimeFilter still reports TimeFiltered=true")
	}
	found := false
	for _, id := range res.FactIDs {
		if id == "old" {
			found = true
		}
	}
	if !found {
		t.Fatalf("NoTimeFilter did not reach the fact outside the window: %v", res.FactIDs)
	}
}
