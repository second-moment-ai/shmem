package store

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

var excludeReads = types.MetaFilter{"shmem_kind": {"read"}}

// seedReadStore holds facts that all mention "deploy": reads
// (shmem_kind=read) that match it best and are newest, a share event, a
// user's own fact tagged kind=read (not a read), a fact whose metadata is
// not valid JSON, and plain facts.
func seedReadStore(t *testing.T) (*FactStore, time.Time) {
	t.Helper()
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		addFactAt(t, s, fmt.Sprintf("plain-%d", i), "notes on the deploy", base.Add(time.Duration(i)*time.Minute))
	}
	addFactMeta(t, s, "user-read", "deploy reading list", base.Add(30*time.Minute), map[string]string{"kind": "read"})
	addFactMeta(t, s, "share", "deploy", base.Add(time.Hour), map[string]string{"kind": "share-event"})
	for i := 0; i < 5; i++ {
		addFactMeta(t, s, fmt.Sprintf("read-%d", i), "deploy deploy deploy", base.Add(2*time.Hour+time.Duration(i)*time.Minute),
			map[string]string{"shmem_kind": "read"})
	}
	if _, err := s.db.Exec(`UPDATE facts SET metadata = 'not json' WHERE id = 'plain-0'`); err != nil {
		t.Fatal(err)
	}
	return s, base
}

func idsOf[T any](xs []T, id func(T) types.FactID) []types.FactID {
	out := make([]types.FactID, len(xs))
	for i, x := range xs {
		out[i] = id(x)
	}
	return out
}

// The exclusion applies inside the keyword search, before its limit: the
// reads match best, yet the top hits are the other facts.
func TestKeywordSearchIn_ExcludeAppliesBeforeLimit(t *testing.T) {
	s, _ := seedReadStore(t)
	hits, err := s.KeywordSearchIn(`"deploy"`, 3, TimeWindow{})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(hits[0].ID), "read-") {
		t.Fatalf("precondition: a read should rank first unfiltered, got %v", idsOf(hits, func(h KeywordHit) types.FactID { return h.ID }))
	}
	hits, err = s.KeywordSearchIn(`"deploy"`, 3, TimeWindow{Exclude: excludeReads})
	if err != nil {
		t.Fatal(err)
	}
	got := idsOf(hits, func(h KeywordHit) types.FactID { return h.ID })
	if len(got) != 3 {
		t.Fatalf("got %v, want 3 hits", got)
	}
	for _, id := range got {
		if strings.HasPrefix(string(id), "read-") {
			t.Errorf("excluded read %s returned: %v", id, got)
		}
	}
	// Missing or invalid metadata is not excluded.
	all, err := s.KeywordSearchIn(`"deploy"`, 0, TimeWindow{Exclude: excludeReads})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(sortedIDs(idsOf(all, func(h KeywordHit) types.FactID { return h.ID }))); got != "[plain-0 plain-1 plain-2 plain-3 plain-4 share user-read]" {
		t.Errorf("got %s", got)
	}
}

// Recency candidates skip the excluded facts before the limit, though
// the reads are the newest.
func TestRecentIDs_Exclude(t *testing.T) {
	s, _ := seedReadStore(t)
	ids, err := s.RecentIDs(TimeWindow{Exclude: excludeReads}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(ids); got != "[share user-read]" {
		t.Errorf("got %s, want [share user-read]", got)
	}
}

// The KNN form widens past excluded neighbours, so the k nearest facts
// that are not excluded come back even when many nearer ones are.
func TestNearestVectors_ExcludeWidensKNN(t *testing.T) {
	s := openTestStore(t)
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	vecs := map[types.FactID][]float32{}
	for i := 0; i < 40; i++ {
		id := fmt.Sprintf("read-%02d", i)
		addFactMeta(t, s, id, "r", base.Add(time.Duration(i)*time.Second), map[string]string{"shmem_kind": "read"})
		vecs[types.FactID(id)] = []float32{1, 0.01}
	}
	for i, v := range [][]float32{{1, 0.5}, {1, 1}, {0.2, 1}} {
		id := fmt.Sprintf("plain-%d", i)
		addFactAt(t, s, id, "p", base.Add(time.Hour+time.Duration(i)*time.Second))
		vecs[types.FactID(id)] = v
	}
	if err := s.SaveVectors("m", vecs); err != nil {
		t.Fatal(err)
	}
	hits, err := s.NearestVectors("m", []float32{1, 0}, 2, time.Time{}, time.Time{}, nil, excludeReads)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(idsOf(hits, func(h types.ScoredFact) types.FactID { return h.FactID })); got != "[plain-0 plain-1]" {
		t.Errorf("got %s, want [plain-0 plain-1]", got)
	}
	// Filtering on the label returns only reads.
	hits, err = s.NearestVectors("m", []float32{1, 0}, 2, time.Time{}, time.Time{}, excludeReads, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if !strings.HasPrefix(string(h.FactID), "read-") {
			t.Errorf("meta {shmem_kind: read} returned %s", h.FactID)
		}
	}
}

func TestAllMatchingMeta_Exclude(t *testing.T) {
	s, _ := seedReadStore(t)
	facts, err := s.AllMatchingMeta(nil, excludeReads)
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(sortedIDs(idsOf(facts, func(f types.Fact) types.FactID { return f.ID }))); got != "[plain-0 plain-1 plain-2 plain-3 plain-4 share user-read]" {
		t.Errorf("got %s", got)
	}
}

// The excluded set is found through the index on the shmem_kind key, not
// by reading every fact row: recall looks it up on every query.
func TestExcludeUsesKindIndex(t *testing.T) {
	s, _ := seedReadStore(t)
	cond, args := excludeReads.SQL("metadata")
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT rowid FROM facts WHERE `+cond, args...)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if len(plan) == 0 || !strings.Contains(strings.Join(plan, " "), readIndex) {
		t.Errorf("plan does not use %s: %q", readIndex, plan)
	}
}

// A store opened read-only that lacks the label's index (last written by a
// shmem from before it) skips the exclusion before the cuts rather than
// scan every fact row on each recall; the caller's exact check is left to
// apply it. A writable store keeps it.
func TestPreCut_ReadOnlyStoreWithoutReadIndex(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	if s := openTestStore(t); s.PreCut(excludeReads).IsZero() {
		t.Fatal("a writable store dropped the exclusion")
	}
	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		addFactAt(t, st, "plain", "notes on the deploy", base)
		addFactMeta(t, st, "read", "deploy deploy", base.Add(time.Minute), map[string]string{"shmem_kind": "read"})
		if _, err := st.db.Exec(`DROP INDEX ` + readIndex); err != nil {
			t.Fatal(err)
		}
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.ReadOnly() {
		t.Fatal("precondition: store should open read-only")
	}
	if got := s.PreCut(excludeReads); !got.IsZero() {
		t.Fatalf("PreCut = %v, want no pre-cut exclusion without the index", got)
	}
	// The searches still answer, the read among them for the exact check.
	hits, err := s.KeywordSearchIn(`"deploy"`, 0, TimeWindow{Exclude: s.PreCut(excludeReads)})
	if err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(sortedIDs(idsOf(hits, func(h KeywordHit) types.FactID { return h.ID }))); got != "[plain read]" {
		t.Errorf("got %s, want [plain read]", got)
	}
}
