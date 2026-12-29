package sharing

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestCommonSession(t *testing.T) {
	at := time.Date(2026, 5, 4, 9, 0, 0, 0, time.UTC)
	fact := func(id, session string, minute int) types.Fact {
		f := types.Fact{ID: types.FactID(id), Timestamp: at.Add(time.Duration(minute) * time.Minute)}
		if session != "" {
			f.Metadata = map[string]string{"session_id": session}
		}
		return f
	}
	for name, c := range map[string]struct {
		facts      []types.Fact
		want, last string
	}{
		"none":             {},
		"no session":       {facts: []types.Fact{fact("a", "", 0)}},
		"one":              {facts: []types.Fact{fact("a", "s", 2), fact("b", "s", 1)}, want: "s", last: "a"},
		"one, and a note":  {facts: []types.Fact{fact("a", "s", 1), fact("note", "", 5)}, want: "s", last: "a"},
		"several sessions": {facts: []types.Fact{fact("a", "s", 1), fact("b", "r", 2), fact("c", "s", 0)}, last: "b"},
	} {
		if got := CommonSession(c.facts); got != c.want {
			t.Errorf("%s: session %q, want %q", name, got, c.want)
		}
		if got := LastInSession(c.facts).ID; string(got) != c.last {
			t.Errorf("%s: last %q, want %q", name, got, c.last)
		}
	}
}
