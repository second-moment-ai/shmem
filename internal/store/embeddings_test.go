package store

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestVectors_SaveLoadRoundTrip(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	want := map[types.FactID][]float32{
		"f1": {0.1, -0.2, 0.3, 0.4},
		"f2": {1.5, 2.5, -3.5, 0.0},
	}
	if err := s.SaveVectors("nomic:test", want); err != nil {
		t.Fatalf("save: %v", err)
	}

	got, err := s.LoadVectors("nomic:test")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 vectors, got %d", len(got))
	}
	for id, wv := range want {
		gv := got[id]
		if len(gv) != len(wv) {
			t.Fatalf("%s dim = %d, want %d", id, len(gv), len(wv))
		}
		for i := range wv {
			if gv[i] != wv[i] {
				t.Errorf("%s[%d] = %v, want %v", id, i, gv[i], wv[i])
			}
		}
	}

	// Different model is a separate key space.
	if other, _ := s.LoadVectors("openai:other"); len(other) != 0 {
		t.Errorf("different model should be empty, got %d", len(other))
	}
}

func TestVectors_DeletedWithFact(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if err := s.Add(types.Fact{
		ID: "f1", Content: "hello", Source: types.SourceUser,
		Timestamp: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"f1": {1, 2, 3}}); err != nil {
		t.Fatal(err)
	}

	// Deleting the fact must drop its vector via the trigger.
	if _, err := s.Delete("f1"); err != nil {
		t.Fatal(err)
	}
	if got, _ := s.LoadVectors("m"); len(got) != 0 {
		t.Errorf("vector should be gone after fact delete, got %d", len(got))
	}
}

func TestVectors_MissingForEachAndRowIDs(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	for i, id := range []string{"a", "b", "c"} {
		addFactAt(t, s, id, "note", base.Add(time.Duration(i)*24*time.Hour))
	}
	if err := s.SaveVectors("m", map[types.FactID][]float32{"a": {1, 0}, "c": {0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveVectors("other", map[types.FactID][]float32{"b": {1, 1}}); err != nil {
		t.Fatal(err)
	}

	missing, err := s.MissingVectorIDs("m", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(missing) != 1 || missing[0] != "b" {
		t.Fatalf("MissingVectorIDs(m) = %v, want [b] (b's vector is another model's)", missing)
	}

	rids := map[types.FactID]int64{}
	for _, id := range []types.FactID{"a", "b", "c"} {
		r, ok, err := s.RowID(id)
		if err != nil || !ok {
			t.Fatalf("RowID(%s) = %d, %v, %v", id, r, ok, err)
		}
		rids[id] = r
	}
	if _, ok, _ := s.RowID("nope"); ok {
		t.Fatal("RowID of a missing fact reported ok")
	}

	got := map[types.FactID]int64{}
	if err := s.ForEachVector("m", 0, func(rid int64, id types.FactID, vec []float32) {
		got[id] = rid
		if len(vec) != 2 {
			t.Errorf("%s: vector length %d", id, len(vec))
		}
	}); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["a"] != rids["a"] || got["c"] != rids["c"] {
		t.Fatalf("ForEachVector(m) = %v, want a and c with rowids %v", got, rids)
	}

	inWin, err := s.RowIDsInWindow(TimeWindow{Since: base.Add(12 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if len(inWin) != 2 || (inWin[0] != rids["b"] && inWin[1] != rids["b"]) {
		t.Fatalf("RowIDsInWindow(since day 0.5) = %v, want rowids of b and c %v", inWin, rids)
	}
}

// The embedding build must find facts without a vector from the primary-key
// indexes alone. Reading the facts table instead means reading every fact's
// content, which is what the build stopped doing.
func TestMissingVectorIDs_ReadsOnlyIndexes(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	rows, err := s.db.Query(`EXPLAIN QUERY PLAN
		SELECT f.id FROM facts f
		WHERE NOT EXISTS (SELECT 1 FROM embeddings e WHERE e.fact_id = f.id AND e.model = ?)`, "m")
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
		if strings.Contains(d, "facts") && !strings.Contains(d, "COVERING INDEX") {
			t.Fatalf("plan reads the facts table: %q (full plan %q)", d, plan)
		}
	}
}
