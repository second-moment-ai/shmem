package view

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestOutcomeProbe runs only the episode step over an existing store and
// writes each session's outcome as JSON lines, to measure how well the
// view infers outcomes from records that carry no pass/fail marker. It
// calls a real model, so it runs only when VIEW_OUTCOME_PROBE_DB names a
// store directory; VIEW_OUTCOME_PROBE_OUT names the output file.
func TestOutcomeProbe(t *testing.T) {
	dir := os.Getenv("VIEW_OUTCOME_PROBE_DB")
	if dir == "" {
		t.Skip("VIEW_OUTCOME_PROBE_DB not set")
	}
	st, err := store.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	l, err := LLMFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	m, err := NewMaintainer(st, l, Options{Concurrency: 16, Log: t.Logf})
	if err != nil {
		t.Fatal(err)
	}
	m.Opt = m.Opt.v2Defaults()
	var all []types.Fact
	cursor := int64(0)
	for {
		facts, _, next, err := st.FactsReceivedAfter(cursor, 0, time.Time{}, time.Time{}, 5000, "")
		if err != nil {
			t.Fatal(err)
		}
		if len(facts) == 0 {
			break
		}
		all = append(all, facts...)
		cursor = next
	}
	groups := groupSessions(all)
	eps, _, calls, failed := m.digest(context.Background(), groups, map[string][]string{})
	t.Logf("%d facts, %d sessions, %d episodes, %d calls, %d failed", len(all), len(groups), len(eps), calls, failed)
	out, err := os.Create(os.Getenv("VIEW_OUTCOME_PROBE_OUT"))
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)
	for _, e := range eps {
		if err := enc.Encode(map[string]string{"session": e.Session, "outcome": e.Outcome}); err != nil {
			t.Fatal(err)
		}
	}
}
