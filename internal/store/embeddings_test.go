package store

import (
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
