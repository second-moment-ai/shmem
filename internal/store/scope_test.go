package store

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// seedScopeStore is seedMetaStore with dev-t1 and dev-t2 in project "p" and
// main-t1 in project "q"; the fifty noise facts have no membership.
func seedScopeStore(t *testing.T) *FactStore {
	t.Helper()
	s, base := seedMetaStore(t)
	for id, p := range map[types.FactID]string{"dev-t1": "p", "dev-t2": "p", "main-t1": "q"} {
		if _, err := s.AddMembership(id, p, "test", base); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

// TimeWindow.Projects applies inside the keyword search, the recency list
// and the vector search, before their limits, alone and with a metadata
// filter; an empty non-nil list matches nothing.
func TestTimeWindowProjects(t *testing.T) {
	s := seedScopeStore(t)

	kw := func(w TimeWindow) string {
		t.Helper()
		hits, err := s.KeywordSearchIn(`"deploy"`, 5, w)
		if err != nil {
			t.Fatal(err)
		}
		ids := make([]types.FactID, len(hits))
		for i, h := range hits {
			ids[i] = h.ID
		}
		return fmt.Sprint(sortedIDs(ids))
	}
	if got, want := kw(TimeWindow{Projects: []string{"p"}}), "[dev-t1 dev-t2]"; got != want {
		t.Errorf("keyword, project p: got %s, want %s", got, want)
	}
	if got, want := kw(TimeWindow{Projects: []string{"p", "q"}, Meta: types.MetaFilter{"thread": {"t1"}}}), "[dev-t1 main-t1]"; got != want {
		t.Errorf("keyword, projects p,q and thread t1: got %s, want %s", got, want)
	}
	if got := kw(TimeWindow{Projects: []string{}}); got != "[]" {
		t.Errorf("keyword, empty scope: got %s, want none", got)
	}

	ids, err := s.RecentIDs(TimeWindow{Projects: []string{"q"}}, 5)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := fmt.Sprint(ids), "[main-t1]"; got != want {
		t.Errorf("recent, project q: got %s, want %s", got, want)
	}

	vecs := map[types.FactID][]float32{"dev-t1": {0.2, 1}, "dev-t2": {1, 1}, "main-t1": {1, 0.1}}
	for i := 0; i < 50; i++ {
		vecs[types.FactID(fmt.Sprintf("noise-%02d", i))] = []float32{1, 0}
	}
	if err := s.SaveVectors("m", vecs); err != nil {
		t.Fatal(err)
	}
	hits, err := s.NearestVectorsScoped("m", []float32{1, 0}, 2, time.Time{}, time.Time{}, nil, []string{"p"})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]types.FactID, len(hits))
	for i, h := range hits {
		got[i] = h.FactID
	}
	if want := "[dev-t2 dev-t1]"; fmt.Sprint(got) != want {
		t.Errorf("vectors, project p: got %v, want %s", got, want)
	}
}
