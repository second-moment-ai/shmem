package qa

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseNearDup(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want *NearDup
		bad  bool
	}{
		{in: "", want: nil},
		{in: "0.9", want: &NearDup{Threshold: 0.9}},
		{in: "1:newest:note", want: &NearDup{Threshold: 1, Newest: true, Note: true}},
		{in: "0", bad: true},
		{in: "1.5", bad: true},
		{in: "0.8:oldest", bad: true},
	} {
		got, err := ParseNearDup(tc.in)
		if tc.bad {
			if err == nil {
				t.Errorf("%q: want error", tc.in)
			}
			continue
		}
		if err != nil {
			t.Fatalf("%q: %v", tc.in, err)
		}
		if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
			t.Errorf("%q: got %+v, want %+v", tc.in, got, tc.want)
		}
	}
}

func TestNearDupCollapse(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "a", Content: "build failed at step 3 with exit code 1 in the test runner", Timestamp: t0},
		{ID: "b", Content: "an unrelated note about the release plan for next week", Timestamp: t0},
		{ID: "c", Content: "Build failed at step 7 with exit code 2 in the test runner", Timestamp: t0.Add(time.Hour)},
	}
	got, gone := (&NearDup{Threshold: 1}).collapse(facts)
	if len(got) != 2 || got[0].ID != "a" || got[1].ID != "b" || len(gone) != 1 || gone[0] != (NearDupCollapsed{ID: "c", Into: "a"}) {
		t.Fatalf("rank: got %v, gone %v", idsOf(got), gone)
	}
	got, gone = (&NearDup{Threshold: 0.9, Newest: true, Note: true}).collapse(facts)
	if len(got) != 2 || got[0].ID != "c" || gone[0] != (NearDupCollapsed{ID: "a", Into: "c"}) {
		t.Fatalf("newest: got %v, gone %v", idsOf(got), gone)
	}
	if want := facts[2].Content + "\n[+1 similar facts not shown]"; got[0].Content != want {
		t.Errorf("note: got %q", got[0].Content)
	}
	if got, _ := (*NearDup)(nil).collapse(facts); len(got) != 3 {
		t.Errorf("off: got %d facts", len(got))
	}
}
