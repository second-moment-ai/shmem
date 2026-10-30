package store

import (
	"fmt"
	"math"
	"math/rand"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func openTestStore(t *testing.T) *FactStore {
	t.Helper()
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func nearestIDs(t *testing.T, s *FactStore, model string, q []float32, k int, since, before time.Time) []types.FactID {
	t.Helper()
	hits, err := s.NearestVectors(model, q, k, since, before)
	if err != nil {
		t.Fatal(err)
	}
	ids := make([]types.FactID, len(hits))
	for i, h := range hits {
		ids[i] = h.FactID
	}
	return ids
}

func TestVectors_NearestRanksByCosine(t *testing.T) {
	s := openTestStore(t)
	now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for _, id := range []string{"a", "b", "c", "d"} {
		addFactAt(t, s, id, "note "+id, now)
	}
	// Unnormalized on purpose: the store compares directions, not lengths.
	if err := s.SaveVectors("m", map[types.FactID][]float32{
		"a": {10, 0, 0},
		"b": {1, 1, 0},
		"c": {0, 3, 0},
		"d": {-1, 0, 0},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveVectors("other", map[types.FactID][]float32{"d": {1, 0}}); err != nil {
		t.Fatal(err)
	}
	hits, err := s.NearestVectors("m", []float32{2, 0, 0}, 10, time.Time{}, time.Time{})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		id    types.FactID
		score float64
	}{{"a", 1}, {"b", 1 / math.Sqrt2}}
	if len(hits) != len(want) { // c is orthogonal and d opposite: both left out
		t.Fatalf("hits = %+v, want a then b", hits)
	}
	for i, w := range want {
		if hits[i].FactID != w.id || math.Abs(hits[i].Score-w.score) > 1e-5 {
			t.Fatalf("hit %d = %+v, want %s at %.4f", i, hits[i], w.id, w.score)
		}
	}
	if n, _ := s.CountVectors("m"); n != 4 {
		t.Errorf("CountVectors(m) = %d, want 4", n)
	}
	if d, _ := s.VectorDim("other"); d != 2 {
		t.Errorf("VectorDim(other) = %d, want 2 (each model has its own table)", d)
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 2}}); err == nil {
		t.Error("saving a vector of another size succeeded")
	}
}

// Deleting a fact deletes its vectors in the same statement (the trigger),
// so a rowid SQLite hands to the next fact never inherits a stale vector.
func TestVectors_DeletedWithFactEvenWhenRowIDIsReused(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	addFactAt(t, s, "a", "one", now)
	addFactAt(t, s, "b", "two", now)
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0}, "b": {0, 1}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Delete("b"); err != nil {
		t.Fatal(err)
	}
	addFactAt(t, s, "c", "three", now) // SQLite reuses b's rowid
	if got := nearestIDs(t, s, "m", []float32{0, 1}, 10, time.Time{}, time.Time{}); len(got) != 0 {
		t.Fatalf("after deleting b, a search near b's vector found %v", got)
	}
	missing, err := s.MissingVectorIDs("m", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != "c" {
		t.Fatalf("MissingVectorIDs = %v, want [c]", missing)
	}
}

func TestVectors_MissingRespectsWatermarkAndModel(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	for _, id := range []string{"a", "b", "c"} {
		addFactAt(t, s, id, "note", now)
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0}, "c": {0, 1}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.MissingVectorIDs("m", 0); len(got) != 1 || got[0] != "b" {
		t.Fatalf("MissingVectorIDs(m) = %v, want [b]", got)
	}
	if got, _ := s.MissingVectorIDs("none", 0); len(got) != 3 {
		t.Fatalf("MissingVectorIDs for a model with no table = %v, want all 3", got)
	}
	top, _ := s.MaxRowID()
	if got, _ := s.MissingVectorIDs("none", top-1); len(got) != 1 || got[0] != "c" {
		t.Fatalf("MissingVectorIDs above rowid %d = %v, want [c]", top-1, got)
	}
}

// A windowed search scans only the weeks the window overlaps, so it must
// return exactly what brute force over the window does: facts on and either
// side of week boundaries, partial weeks at both ends, open sides, and
// windows with fewer facts than k.
func TestVectors_WindowMatchesBruteForce(t *testing.T) {
	s := openTestStore(t)
	rng := rand.New(rand.NewSource(7))
	week := 7 * 24 * time.Hour
	base := time.UnixMilli(vecWeek(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()) * vecWeekMs).UTC()
	var facts []vecTestFact
	vecs := map[types.FactID][]float32{}
	add := func(ts time.Time) {
		v := make([]float32, 6)
		for i := range v {
			v[i] = float32(rng.NormFloat64())
		}
		id := fmt.Sprintf("f%05d", len(facts))
		addFactAt(t, s, id, "note", ts)
		facts = append(facts, vecTestFact{id, ts, v})
		vecs[types.FactID(id)] = v
	}
	for i := 0; i < 1500; i++ {
		add(base.Add(-2*week + time.Duration(rng.Int63n(int64(10*week)))))
	}
	for w := -2; w <= 8; w++ {
		for _, d := range []time.Duration{-time.Millisecond, 0, time.Millisecond} {
			add(base.Add(time.Duration(w)*week + d))
		}
	}
	if err := s.SaveVectors("m", vecs); err != nil {
		t.Fatal(err)
	}

	brute := func(q []float32, since, before time.Time, k int) []types.FactID {
		type sc struct {
			id  string
			sim float64
		}
		var in []sc
		for _, x := range facts {
			if (!since.IsZero() && x.ts.Before(since)) || (!before.IsZero() && x.ts.After(before)) {
				continue
			}
			var dot, n, qn float64
			for i := range q {
				dot += float64(q[i]) * float64(x.v[i])
				n += float64(x.v[i]) * float64(x.v[i])
				qn += float64(q[i]) * float64(q[i])
			}
			if sim := dot / math.Sqrt(n*qn); sim > 0 {
				in = append(in, sc{x.id, sim})
			}
		}
		sort.Slice(in, func(i, j int) bool { return in[i].sim > in[j].sim })
		var ids []types.FactID
		for i := 0; i < len(in) && i < k; i++ {
			ids = append(ids, types.FactID(in[i].id))
		}
		return ids
	}

	type win struct {
		name          string
		since, before time.Time
	}
	wins := []win{
		{"one week", base, base.Add(week - time.Millisecond)},
		{"straddling a boundary", base.Add(2*week - time.Millisecond), base.Add(2 * week)},
		{"partial weeks both ends", base.Add(week / 3), base.Add(3*week + week/2)},
		{"since only", base.Add(5*week + time.Hour), time.Time{}},
		{"before only", time.Time{}, base.Add(-week + time.Hour)},
		{"unbounded", time.Time{}, time.Time{}},
	}
	for i := 0; i < 60; i++ {
		a := base.Add(-3*week + time.Duration(rng.Int63n(int64(12*week))))
		wins = append(wins, win{fmt.Sprintf("random %d", i), a, a.Add(time.Duration(rng.Int63n(int64(4 * week))))})
	}
	for _, w := range wins {
		for _, k := range []int{1, 10, 1000} {
			q := make([]float32, 6)
			for i := range q {
				q[i] = float32(rng.NormFloat64())
			}
			got := nearestIDs(t, s, "m", q, k, w.since, w.before)
			want := brute(q, w.since, w.before, k)
			// The store pads each bound by a millisecond (callers recheck), so
			// drop facts just outside before comparing.
			got = keepInWindow(got, factTimes(facts), w.since, w.before)
			if !sameRanking(got, want, vecs, q) {
				t.Fatalf("%s k=%d: got %d ids %v..., want %d ids %v...", w.name, k, len(got), head(got), len(want), head(want))
			}
		}
	}
}

type vecTestFact struct {
	id string
	ts time.Time
	v  []float32
}

func factTimes(fs []vecTestFact) map[types.FactID]time.Time {
	out := map[types.FactID]time.Time{}
	for _, f := range fs {
		out[types.FactID(f.id)] = f.ts
	}
	return out
}

func keepInWindow(ids []types.FactID, ts map[types.FactID]time.Time, since, before time.Time) []types.FactID {
	w := TimeWindow{Since: since, Before: before}
	var out []types.FactID
	for _, id := range ids {
		if w.Contains(ts[id]) {
			out = append(out, id)
		}
	}
	return out
}

// sameRanking reports whether got and want hold the same facts in the same
// order, allowing swaps between facts whose similarities differ only by
// float32 rounding (sqlite-vec computes in float32).
func sameRanking(got, want []types.FactID, vecs map[types.FactID][]float32, q []float32) bool {
	n := min(len(got), len(want))
	if len(got) < len(want) && len(want)-len(got) > 2 || len(got) > len(want) {
		return false
	}
	cos := func(id types.FactID) float64 {
		v := vecs[id]
		var dot, a, b float64
		for i := range q {
			dot += float64(q[i]) * float64(v[i])
			a += float64(v[i]) * float64(v[i])
			b += float64(q[i]) * float64(q[i])
		}
		return dot / math.Sqrt(a*b)
	}
	for i := 0; i < n; i++ {
		if got[i] != want[i] && math.Abs(cos(got[i])-cos(want[i])) > 1e-5 {
			return false
		}
	}
	return true
}

func head(ids []types.FactID) []types.FactID {
	if len(ids) > 5 {
		return ids[:5]
	}
	return ids
}

// More results than a KNN query can return scores every row instead.
func TestVectors_LargeKScoresEveryRow(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	vecs := map[types.FactID][]float32{}
	for i := 0; i < vecMaxK+50; i++ {
		id := fmt.Sprintf("f%05d", i)
		addFactAt(t, s, id, "note", now)
		vecs[types.FactID(id)] = []float32{1, float32(i) / 1000}
	}
	if err := s.SaveVectors("m", vecs); err != nil {
		t.Fatal(err)
	}
	got := nearestIDs(t, s, "m", []float32{1, 0}, vecMaxK+100, time.Time{}, time.Time{})
	if len(got) != vecMaxK+50 || got[0] != "f00000" || got[len(got)-1] != types.FactID(fmt.Sprintf("f%05d", vecMaxK+49)) {
		t.Fatalf("got %d results from %s to %s", len(got), got[0], got[len(got)-1])
	}
}

// insertLegacyVector writes a vector the way stores before vec0 did.
func insertLegacyVector(t *testing.T, s *FactStore, model, id string, v []float32) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO embeddings (fact_id, model, vec) VALUES (?, ?, ?)`, id, model, float32sToBlob(v)); err != nil {
		t.Fatal(err)
	}
}

// A model's first vec table takes over its rows from the old embeddings
// table, and leaves rows of the wrong size to be embedded again.
func TestVectors_AdoptsLegacyEmbeddings(t *testing.T) {
	s := openTestStore(t)
	now := time.Now().UTC()
	for _, id := range []string{"a", "b", "c"} {
		addFactAt(t, s, id, "note", now)
	}
	insertLegacyVector(t, s, "m", "a", []float32{1, 0, 0})
	insertLegacyVector(t, s, "m", "b", []float32{1, 0}) // wrong size
	insertLegacyVector(t, s, "other", "c", []float32{0, 1, 0})

	if err := s.SaveVectors("m", map[types.FactID][]float32{"c": {0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if got := nearestIDs(t, s, "m", []float32{1, 0, 0}, 1, time.Time{}, time.Time{}); len(got) != 1 || got[0] != "a" {
		t.Fatalf("adopted vector for a not found: %v", got)
	}
	if got, _ := s.MissingVectorIDs("m", 0); len(got) != 1 || got[0] != "b" {
		t.Fatalf("MissingVectorIDs(m) = %v, want [b] (its old vector was the wrong size)", got)
	}
	var left int
	s.db.QueryRow(`SELECT count(*) FROM embeddings WHERE model = 'm'`).Scan(&left)
	if left != 0 {
		t.Errorf("%d old rows for m left behind", left)
	}
	s.db.QueryRow(`SELECT count(*) FROM embeddings WHERE model = 'other'`).Scan(&left)
	if left != 1 {
		t.Errorf("another model's old rows were touched: %d left, want 1", left)
	}
}

func TestVectors_ResetDropsTable(t *testing.T) {
	s := openTestStore(t)
	addFactAt(t, s, "a", "note", time.Now().UTC())
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := s.ResetVectors("m"); err != nil {
		t.Fatal(err)
	}
	if d, _ := s.VectorDim("m"); d != 0 {
		t.Fatalf("VectorDim after reset = %d", d)
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0, 0}}); err != nil {
		t.Fatalf("save at a new size after reset: %v", err)
	}
	// Deleting a fact still works: the old table's trigger went with it.
	if _, err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
}

// A read-only store that predates vec tables searches its old vectors from
// a temp-schema table, and keeps vectors embedded this run there too.
func TestVectors_ReadOnlyLegacyStoreUsesTempTable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores file permissions")
	}
	now := time.Now().UTC()
	dir := makeReadOnlyStore(t, func(st *FactStore) {
		for _, id := range []string{"a", "b"} {
			addFactAt(t, st, id, "note", now)
		}
		insertLegacyVector(t, st, "m", "a", []float32{1, 0})
	})
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !s.ReadOnly() {
		t.Fatal("store opened writable")
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"b": {0, 1}}); err != nil {
		t.Fatalf("save on a read-only store: %v", err)
	}
	if got := nearestIDs(t, s, "m", []float32{1, 0.1}, 2, time.Time{}, time.Time{}); len(got) != 2 || got[0] != "a" {
		t.Fatalf("read-only search = %v, want a then b", got)
	}
	if got, _ := s.MissingVectorIDs("m", 0); len(got) != 0 {
		t.Fatalf("MissingVectorIDs = %v, want none", got)
	}
}

// Finding facts without a vector must read only indexes, never fact
// content: it runs on every build over the whole store.
func TestMissingVectorIDs_ReadsOnlyIndexes(t *testing.T) {
	s := openTestStore(t)
	addFactAt(t, s, "a", "note", time.Now().UTC())
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0}}); err != nil {
		t.Fatal(err)
	}
	tbl, _, _ := s.vecTableLocked("m")
	rows, err := s.db.Query(fmt.Sprintf(`EXPLAIN QUERY PLAN
		SELECT f.id FROM facts f WHERE f.rowid > ?
		AND NOT EXISTS (SELECT 1 FROM %s_rowids r WHERE r.rowid = f.rowid)`, tbl.name), 0)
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
	t.Logf("plan: %q", plan)
	for _, d := range plan {
		if strings.Contains(d, "SCAN f") && !strings.Contains(d, "INDEX") {
			t.Fatalf("plan reads the facts table: %q (full plan %q)", d, plan)
		}
	}
}

func TestVectors_AdoptedVectorsAreFoundByWindow(t *testing.T) {
	s := openTestStore(t)
	times := map[string]time.Time{
		"old":    time.Date(1969, 12, 25, 0, 0, 0, 0, time.UTC),
		"edge":   time.UnixMilli(vecWeek(time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC).UnixMilli()) * vecWeekMs).UTC(),
		"recent": time.Date(2026, 3, 20, 0, 0, 0, 0, time.UTC),
	}
	for id, ts := range times {
		addFactAt(t, s, id, "note", ts)
		insertLegacyVector(t, s, "m", id, []float32{3, 4})
	}
	if err := s.PrepareVectors("m", 2); err != nil {
		t.Fatal(err)
	}
	for id, ts := range times {
		got := nearestIDs(t, s, "m", []float32{3, 4}, 5, ts, ts)
		if len(got) != 1 || got[0] != types.FactID(id) {
			t.Errorf("window at %s's own instant found %v", id, got)
		}
	}
	hits, _ := s.NearestVectors("m", []float32{3, 4}, 1, time.Time{}, time.Time{})
	if len(hits) != 1 || math.Abs(hits[0].Score-1) > 1e-5 {
		t.Errorf("adopted vector not normalized: %+v", hits)
	}
}
