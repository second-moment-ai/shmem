package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSampleByAuthor(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer s.Close()

	base := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	est := time.FixedZone("EST", -5*3600)
	add := func(id, caller, owner string, src types.Source, ts time.Time) {
		t.Helper()
		if err := s.Add(types.Fact{ID: types.FactID(id), Content: id, Source: src,
			Timestamp: ts, CallerUser: caller, OwnerUser: owner}); err != nil {
			t.Fatalf("add %s: %v", id, err)
		}
	}
	// Twenty of alice's statements, one per day. Odd days are written in
	// a non-UTC offset so a lexicographic sort would misorder them.
	for d := 0; d < 20; d++ {
		ts := base.AddDate(0, 0, d)
		if d%2 == 1 {
			ts = ts.In(est)
		}
		add(fmt.Sprintf("alice-%02d", d), "alice@laptop", "alice@laptop", types.SourceUser, ts)
	}
	add("alice-tool", "alice@laptop", "alice@laptop", types.SourceTool, base.AddDate(0, 0, 30))
	add("alice-owned", "bot", "alice", types.SourceLLM, base.AddDate(0, 0, 25))
	add("bob-1", "bob", "bob", types.SourceUser, base.AddDate(0, 0, 26))

	ids := func(fs []types.Fact) []string {
		out := make([]string, len(fs))
		for i, f := range fs {
			out[i] = string(f.ID)
		}
		return out
	}
	sources := []types.Source{types.SourceUser, types.SourceLLM}

	t.Run("spreads across the timeline, newest first", func(t *testing.T) {
		got, err := s.SampleByAuthor(AuthorSample{Users: []string{"alice@laptop"}, Sources: sources, N: 4})
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"alice-15", "alice-10", "alice-05", "alice-00"}
		if fmt.Sprint(ids(got)) != fmt.Sprint(want) {
			t.Errorf("got %v, want %v", ids(got), want)
		}
	})

	t.Run("matches either spelling on caller or owner, skips other sources", func(t *testing.T) {
		got, err := s.SampleByAuthor(AuthorSample{Users: []string{"", "alice@laptop", "alice"}, Sources: sources, N: 100})
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 21 || got[0].ID != "alice-owned" {
			t.Errorf("got %d facts starting %v, want 21 starting alice-owned", len(got), ids(got[:1]))
		}
		for _, f := range got {
			if f.ID == "alice-tool" || f.ID == "bob-1" {
				t.Errorf("unexpected fact %s", f.ID)
			}
		}
	})

	t.Run("honors the time window", func(t *testing.T) {
		got, err := s.SampleByAuthor(AuthorSample{Users: []string{"alice@laptop"}, Sources: sources,
			Since: base.AddDate(0, 0, 18), Before: base.AddDate(0, 0, 20), N: 10})
		if err != nil {
			t.Fatal(err)
		}
		if fmt.Sprint(ids(got)) != "[alice-19 alice-18]" {
			t.Errorf("got %v, want [alice-19 alice-18]", ids(got))
		}
	})

	t.Run("no users or no budget returns nothing", func(t *testing.T) {
		for _, q := range []AuthorSample{{Users: []string{""}, N: 5}, {Users: []string{"alice"}}} {
			if got, err := s.SampleByAuthor(q); err != nil || len(got) != 0 {
				t.Errorf("SampleByAuthor(%+v) = %v, %v; want none", q, ids(got), err)
			}
		}
	})
}
