package identsplit_test

import (
	"os"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/identsplit"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// TestMain turns the experiment on for this test binary only, before
// anything reads it.
func TestMain(m *testing.M) {
	os.Setenv(identsplit.EnvVar, "1")
	os.Exit(m.Run())
}

func TestPartsIndexFindsAndForgets(t *testing.T) {
	s, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	now := time.Now().UTC()
	facts := []types.Fact{
		{ID: "a", Content: "[Edit] src/widgetFactory.go\nadded makeWidget", Source: types.SourceTool, Timestamp: now},
		{ID: "b", Content: "[user] unrelated note", Source: types.SourceUser, Timestamp: now},
	}
	for _, f := range facts {
		if err := s.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	ids := func(match string) []types.FactID {
		hits, err := s.KeywordSearch(match, 10)
		if err != nil {
			t.Fatal(err)
		}
		var out []types.FactID
		for _, h := range hits {
			out = append(out, h.ID)
		}
		return out
	}
	if got := ids(`"factory"`); len(got) != 1 || got[0] != "a" {
		t.Fatalf("part of a camelCase name: got %v, want [a]", got)
	}
	if got := ids(`"widgetfactory"`); len(got) != 1 || got[0] != "a" {
		t.Fatalf("whole name: got %v, want [a]", got)
	}
	if got := ids(`"unrelated"`); len(got) != 1 || got[0] != "b" {
		t.Fatalf("plain word: got %v, want [b]", got)
	}
	if _, err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if got := ids(`"factory"`); len(got) != 0 {
		t.Fatalf("after delete: got %v, want none", got)
	}
}
