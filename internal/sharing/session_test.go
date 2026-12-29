package sharing

import (
	"strings"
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

func TestSessionViewFit(t *testing.T) {
	long := strings.Repeat("é", 500)
	v := SessionView{Fact: SessionFact{Content: "short"}, Before: []SessionFact{{Content: long}}, After: []SessionFact{{Content: long}, {Content: "brief"}}}
	v.Fit(110)
	if v.Fact.Content != "short" || v.After[1].Content != "brief" || v.Fact.Truncated || v.After[1].Truncated {
		t.Errorf("short facts were cut: %+v", v)
	}
	for _, f := range []SessionFact{v.Before[0], v.After[0]} {
		if f.Content != strings.Repeat("é", 50) || !f.Truncated {
			t.Errorf("a long fact = %q, truncated %v; want 50 characters, cut", f.Content, f.Truncated)
		}
	}
}
