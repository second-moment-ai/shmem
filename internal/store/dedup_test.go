package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// New store methods backing hosted-mode sync (issue #113):
//   FactStore.FindByDedupKey(key) — idempotency lookup
//   FactStore.FactsSince(cutoff, limit, project) — sync-pull source

func newTestStore(t *testing.T) *FactStore {
	t.Helper()
	dir := t.TempDir()
	s, err := Open(filepath.Join(dir, "facts"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func TestFindByDedupKey_RoundTrip(t *testing.T) {
	s := newTestStore(t)
	want := types.Fact{
		ID:        types.NewFactID(),
		Content:   "hosted-mode sync fact",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		DedupKey:  "k-1",
	}
	if err := s.Add(want); err != nil {
		t.Fatalf("Add: %v", err)
	}

	got, err := s.FindByDedupKey("k-1")
	if err != nil {
		t.Fatalf("FindByDedupKey: %v", err)
	}
	if got == nil {
		t.Fatal("expected to find the fact, got nil")
	}
	if got.ID != want.ID {
		t.Errorf("returned ID %s, want %s", got.ID, want.ID)
	}
	if got.DedupKey != "k-1" {
		t.Errorf("DedupKey on returned fact = %q", got.DedupKey)
	}
}

// Empty key short-circuits to nil — the partial unique index doesn't
// constrain NULL dedup_keys, so a lookup by empty key would be ambiguous.
// Asserting the explicit no-op behavior pins this contract.
func TestFindByDedupKey_EmptyKeyReturnsNil(t *testing.T) {
	s := newTestStore(t)
	_ = s.Add(types.Fact{ID: types.NewFactID(), Content: "a", Source: types.SourceUser, Timestamp: time.Now()}) // no DedupKey

	got, err := s.FindByDedupKey("")
	if err != nil {
		t.Errorf("empty key should not error: %v", err)
	}
	if got != nil {
		t.Errorf("empty key should return nil, got %+v", got)
	}
}

// Miss returns (nil, nil) — distinct from an error.
func TestFindByDedupKey_Miss(t *testing.T) {
	s := newTestStore(t)
	got, err := s.FindByDedupKey("never-inserted")
	if err != nil {
		t.Errorf("miss should not error: %v", err)
	}
	if got != nil {
		t.Errorf("miss should return nil, got %+v", got)
	}
}

// Insert with a duplicate dedup_key must fail at the unique index, with
// ErrDuplicateDedupKey in the error. Writers that check FindByDedupKey
// first can still reach it when two of them race, as concurrent capture
// hooks do, and they tell this case apart from a real failure.
func TestAdd_DuplicateDedupKeyErrors(t *testing.T) {
	s := newTestStore(t)
	f1 := types.Fact{ID: types.NewFactID(), Content: "one", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "same"}
	f2 := types.Fact{ID: types.NewFactID(), Content: "two", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "same"}
	f3 := types.Fact{ID: types.NewFactID(), Content: "three", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "same"}

	if err := s.Add(f1); err != nil {
		t.Fatalf("first Add: %v", err)
	}
	err := s.Add(f2)
	if err == nil {
		t.Fatal("second Add with same dedup_key should fail (unique index)")
	}
	if !errors.Is(err, ErrDuplicateDedupKey) {
		t.Errorf("Add error = %v, want ErrDuplicateDedupKey", err)
	}
	if _, err := s.AddWithLog(f3, func(usage.DBTX) error { return nil }); !errors.Is(err, ErrDuplicateDedupKey) {
		t.Errorf("AddWithLog error = %v, want ErrDuplicateDedupKey", err)
	}
}

// Another constraint failure, such as a repeated fact id, is not a
// duplicate dedup_key.
func TestAdd_DuplicateIDIsNotDedupConflict(t *testing.T) {
	s := newTestStore(t)
	f := types.Fact{ID: types.NewFactID(), Content: "one", Source: types.SourceUser, Timestamp: time.Now(), DedupKey: "a"}
	if err := s.Add(f); err != nil {
		t.Fatalf("first Add: %v", err)
	}
	f.DedupKey = "b"
	err := s.Add(f)
	if err == nil {
		t.Fatal("second Add with the same id should fail")
	}
	if errors.Is(err, ErrDuplicateDedupKey) {
		t.Errorf("duplicate id reported as ErrDuplicateDedupKey: %v", err)
	}
}

func TestFactsSince_OrderingAndLimit(t *testing.T) {
	s := newTestStore(t)
	base := time.Now().Add(-1 * time.Hour)
	for i := 0; i < 5; i++ {
		err := s.Add(types.Fact{
			ID:        types.NewFactID(),
			Content:   "fact " + string(rune('a'+i)),
			Source:    types.SourceUser,
			Timestamp: base.Add(time.Duration(i) * time.Minute),
		})
		if err != nil {
			t.Fatalf("seed %d: %v", i, err)
		}
	}

	// Cutoff between item 1 and 2 → should return 3 facts (indices 2, 3, 4).
	cutoff := base.Add(90 * time.Second)
	got, err := s.FactsSince(cutoff, 0, "")
	if err != nil {
		t.Fatalf("FactsSince: %v", err)
	}
	if len(got) != 3 {
		t.Errorf("got %d facts, want 3", len(got))
	}
	// Ordering must be ascending; verify each fact is later than the previous.
	for i := 1; i < len(got); i++ {
		if !got[i].Timestamp.After(got[i-1].Timestamp) {
			t.Errorf("facts out of order at index %d: %v then %v", i, got[i-1].Timestamp, got[i].Timestamp)
		}
	}

	// Limit clamps the result.
	limited, err := s.FactsSince(cutoff, 2, "")
	if err != nil {
		t.Fatalf("FactsSince limit: %v", err)
	}
	if len(limited) != 2 {
		t.Errorf("got %d with limit=2, want 2", len(limited))
	}
}

// Strictly-greater-than semantics: facts at exactly the cutoff timestamp
// are excluded. That's important for sync-pull — clients pass their
// last-seen-timestamp and shouldn't get the boundary fact back.
func TestFactsSince_BoundaryStrictlyAfter(t *testing.T) {
	s := newTestStore(t)
	t0 := time.Now()
	_ = s.Add(types.Fact{ID: types.NewFactID(), Content: "at boundary", Source: types.SourceUser, Timestamp: t0})
	_ = s.Add(types.Fact{ID: types.NewFactID(), Content: "after", Source: types.SourceUser, Timestamp: t0.Add(time.Second)})

	got, err := s.FactsSince(t0, 0, "")
	if err != nil {
		t.Fatalf("FactsSince: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d facts, want 1 (boundary excluded)", len(got))
	}
	if got[0].Content != "after" {
		t.Errorf("wrong fact returned: %q", got[0].Content)
	}
}

// The timestamp column holds RFC3339 with mixed offsets ("…Z" from
// imports/seeds, "…-04:00" from live writes). Comparison and ordering
// must treat them as instants: lexicographically, "15:33:00-04:00"
// sorts before "19:32:00Z" even though it's the later instant, so a
// UTC cursor silently excluded same-day local-offset facts (issue #387
// follow-up: a scan reported 0 facts with fresh captures present).
func TestFactsSince_MixedOffsetsCompareAsInstants(t *testing.T) {
	s := newTestStore(t)
	edt := time.FixedZone("EDT", -4*3600)
	seed := []types.Fact{
		{ID: types.NewFactID(), Content: "utc before cursor", Source: types.SourceUser,
			Timestamp: time.Date(2026, 9, 2, 19, 0, 0, 0, time.UTC)},
		{ID: types.NewFactID(), Content: "local after cursor", Source: types.SourceUser,
			Timestamp: time.Date(2026, 9, 2, 15, 33, 0, 0, edt)}, // = 19:33Z
		{ID: types.NewFactID(), Content: "utc after cursor", Source: types.SourceUser,
			Timestamp: time.Date(2026, 9, 2, 19, 45, 0, 0, time.UTC)},
		{ID: types.NewFactID(), Content: "local latest", Source: types.SourceUser,
			Timestamp: time.Date(2026, 9, 2, 16, 0, 0, 0, edt)}, // = 20:00Z
	}
	for _, f := range seed {
		if err := s.Add(f); err != nil {
			t.Fatalf("Add %q: %v", f.Content, err)
		}
	}

	cursor := time.Date(2026, 9, 2, 19, 32, 0, 0, time.UTC)
	got, err := s.FactsSince(cursor, 0, "")
	if err != nil {
		t.Fatalf("FactsSince: %v", err)
	}
	want := []string{"local after cursor", "utc after cursor", "local latest"}
	if len(got) != len(want) {
		t.Fatalf("got %d facts, want %d: %+v", len(got), len(want), got)
	}
	// Ascending by INSTANT: "local latest" (16:00-04:00 = 20:00Z) sorts
	// last even though its string sorts before "utc after cursor".
	for i, w := range want {
		if got[i].Content != w {
			t.Errorf("position %d: got %q, want %q", i, got[i].Content, w)
		}
	}
}

// Same mixed-offset class on the prune-path selector, where a wrong
// answer is destructive: a local-offset fact NEWER than the cutoff
// must not be selected for pruning just because its string sorts low.
func TestAllBefore_MixedOffsetsCompareAsInstants(t *testing.T) {
	s := newTestStore(t)
	edt := time.FixedZone("EDT", -4*3600)
	old := types.Fact{ID: types.NewFactID(), Content: "truly old", Source: types.SourceUser,
		Timestamp: time.Date(2026, 9, 2, 15, 0, 0, 0, edt)} // = 19:00Z
	fresh := types.Fact{ID: types.NewFactID(), Content: "newer than cutoff", Source: types.SourceUser,
		Timestamp: time.Date(2026, 9, 2, 15, 45, 0, 0, edt)} // = 19:45Z
	for _, f := range []types.Fact{old, fresh} {
		if err := s.Add(f); err != nil {
			t.Fatalf("Add %q: %v", f.Content, err)
		}
	}

	cutoff := time.Date(2026, 9, 2, 19, 30, 0, 0, time.UTC)
	got, err := s.AllBefore(cutoff, "")
	if err != nil {
		t.Fatalf("AllBefore: %v", err)
	}
	if len(got) != 1 || got[0].Content != "truly old" {
		t.Fatalf("AllBefore selected wrong facts (want only %q): %+v", "truly old", got)
	}
}

// Project scoping filters the result. Empty project means all-projects.
func TestFactsSince_ProjectFilter(t *testing.T) {
	s := newTestStore(t)
	base := time.Now()
	_ = s.Add(types.Fact{ID: types.NewFactID(), Content: "in project A", Source: types.SourceUser, Timestamp: base.Add(time.Second), Project: "a"})
	_ = s.Add(types.Fact{ID: types.NewFactID(), Content: "in project B", Source: types.SourceUser, Timestamp: base.Add(2 * time.Second), Project: "b"})

	cutoff := base
	allProjects, _ := s.FactsSince(cutoff, 0, "")
	if len(allProjects) != 2 {
		t.Errorf("empty filter: got %d, want 2", len(allProjects))
	}
	onlyA, _ := s.FactsSince(cutoff, 0, "a")
	if len(onlyA) != 1 || onlyA[0].Project != "a" {
		t.Errorf("project=a: got %+v", onlyA)
	}
}

// MarkDedupKey sets a key only on a row that has none, never one another
// row holds, and leaves the row findable by keyword.
func TestMarkDedupKey(t *testing.T) {
	s := newTestStore(t)
	add := func(content, key string) types.FactID {
		t.Helper()
		id := types.NewFactID()
		if err := s.Add(types.Fact{ID: id, Content: content, Source: types.SourceUser, Timestamp: time.Now(), DedupKey: key}); err != nil {
			t.Fatal(err)
		}
		return id
	}
	unkeyed := add("stranded marmalade fact", "")
	keyed := add("already keyed", "k-held")

	for _, c := range []struct {
		id   types.FactID
		key  string
		want bool
	}{
		{keyed, "k-other", false},  // has a key: untouched
		{unkeyed, "k-held", false}, // key held by another row: ignored
		{unkeyed, "", false},
		{unkeyed, "k-new", true},
		{unkeyed, "k-newer", false},
	} {
		got, err := s.MarkDedupKey(c.id, c.key)
		if err != nil || got != c.want {
			t.Errorf("MarkDedupKey(%s, %q) = %v, %v; want %v", c.id, c.key, got, err, c.want)
		}
	}
	if f, _ := s.FindByDedupKey("k-new"); f == nil || f.ID != unkeyed {
		t.Errorf("k-new resolves to %+v, want %s", f, unkeyed)
	}
	if f, _ := s.FindByDedupKey("k-held"); f == nil || f.ID != keyed {
		t.Errorf("k-held resolves to %+v, want %s", f, keyed)
	}
	hits, err := s.KeywordSearch("marmalade", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != unkeyed {
		t.Errorf("keyword search after mark = %+v, %v; want the marked fact once", hits, err)
	}
}
