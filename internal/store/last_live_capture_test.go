package store

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// LastLiveCapture exists to separate two things a fact count cannot: history
// that was imported, and conversation that was captured as it happened. On the
// store can fill up normally and answer every read correctly, entirely from
// imported facts, while the hooks have never fired once.

func addCaptureFact(t *testing.T, s *FactStore, content string, ts time.Time, meta map[string]string) {
	t.Helper()
	f := types.Fact{
		ID:          types.FactID(content),
		Content:     content,
		Source:      types.SourceUser,
		Timestamp:   ts,
		CallerAgent: "claude-code",
		Metadata:    meta,
	}
	if err := s.Add(f); err != nil {
		t.Fatalf("add %q: %v", content, err)
	}
}

// The case that matters. A store holding nothing but imports has never
// captured anything live, however many facts it holds and however recent they
// are — and `shmem ask` will answer from them perfectly well.
func TestLastLiveCapture_ImportedFactsDoNotCount(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UTC()
	imported := map[string]string{"imported_from": "claude", "session_id": "abc"}
	addCaptureFact(t, s, "imported turn one", now.Add(-2*time.Hour), imported)
	addCaptureFact(t, s, "imported turn two", now.Add(-1*time.Minute), imported)

	_, ok, err := s.LastLiveCapture()
	if err != nil {
		t.Fatalf("LastLiveCapture: %v", err)
	}
	if ok {
		t.Error("a store of imported facts must report no live capture — this is the state that reads as healthy indefinitely")
	}
}

// A live fact is found, and the import timestamps around it do not displace
// it even when they are newer.
func TestLastLiveCapture_FindsLiveFactAmongNewerImports(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	now := time.Now().UTC().Truncate(time.Second)
	live := now.Add(-30 * time.Minute)
	addCaptureFact(t, s, "captured live", live, map[string]string{"caller_user": "someone@host"})
	addCaptureFact(t, s, "imported later", now, map[string]string{"imported_from": "claude"})

	got, ok, err := s.LastLiveCapture()
	if err != nil {
		t.Fatalf("LastLiveCapture: %v", err)
	}
	if !ok {
		t.Fatal("expected the live fact to be found")
	}
	if !got.Equal(live) {
		t.Errorf("expected the live fact's timestamp %s, got %s", live, got)
	}
}

// A fact with no metadata at all is a live write, not an import. Older facts
// predate the metadata the importers stamp, so treating "no metadata" as
// "imported" would report healthy pipelines as dead.
func TestLastLiveCapture_FactWithoutMetadataCountsAsLive(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ts := time.Now().UTC().Truncate(time.Second).Add(-5 * time.Minute)
	addCaptureFact(t, s, "no metadata at all", ts, nil)

	got, ok, err := s.LastLiveCapture()
	if err != nil {
		t.Fatalf("LastLiveCapture: %v", err)
	}
	if !ok || !got.Equal(ts) {
		t.Errorf("expected %s to count as a live capture; ok=%v got=%s", ts, ok, got)
	}
}

// An empty store is not a failure — it is a fresh install.
func TestLastLiveCapture_EmptyStore(t *testing.T) {
	s, err := Open(tempDir(t))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if _, ok, err := s.LastLiveCapture(); err != nil || ok {
		t.Errorf("empty store: expected no live capture and no error; ok=%v err=%v", ok, err)
	}
}
