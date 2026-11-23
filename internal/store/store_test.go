package store

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "shmem-store-test-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

func TestOpen_CreatesDB(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	dbPath := filepath.Join(dir, "shmem.db")
	if _, err := os.Stat(dbPath); os.IsNotExist(err) {
		t.Error("expected shmem.db to be created")
	}
}

func TestOpen_CreatesDirectory(t *testing.T) {
	dir := tempDir(t)
	subdir := filepath.Join(dir, "nested", "path")
	s, err := Open(subdir)
	if err != nil {
		t.Fatalf("Open failed: %v", err)
	}
	defer s.Close()

	if _, err := os.Stat(subdir); os.IsNotExist(err) {
		t.Error("expected directory to be created")
	}
}

func TestAddAndGet_Roundtrip(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ts := time.Date(2024, 6, 15, 10, 30, 0, 0, time.UTC)
	fact := types.Fact{
		ID:        "test-id-1",
		Content:   "hello world",
		Source:    types.SourceUser,
		Timestamp: ts,
		Metadata:  map[string]string{"key": "value"},
	}

	if err := s.Add(fact); err != nil {
		t.Fatalf("Add failed: %v", err)
	}

	got, err := s.Get("test-id-1")
	if err != nil {
		t.Fatalf("Get failed: %v", err)
	}
	if got == nil {
		t.Fatal("Get returned nil")
	}
	if got.ID != "test-id-1" {
		t.Errorf("ID = %q, want %q", got.ID, "test-id-1")
	}
	if got.Content != "hello world" {
		t.Errorf("Content = %q, want %q", got.Content, "hello world")
	}
	if got.Source != types.SourceUser {
		t.Errorf("Source = %q, want %q", got.Source, types.SourceUser)
	}
	if !got.Timestamp.Equal(ts) {
		t.Errorf("Timestamp = %v, want %v", got.Timestamp, ts)
	}
	if got.Metadata["key"] != "value" {
		t.Errorf("Metadata[key] = %q, want %q", got.Metadata["key"], "value")
	}
}

func TestAdd_DuplicateIDFails(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	fact := types.NewFact("test content", types.SourceUser)
	fact.ID = "dup-id"

	if err := s.Add(fact); err != nil {
		t.Fatalf("first Add failed: %v", err)
	}

	err = s.Add(fact)
	if err == nil {
		t.Error("expected error for duplicate ID, got nil")
	}
}

func TestDelete_ReturnsTrueFalse(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	fact := types.NewFact("deletable", types.SourceUser)
	if err := s.Add(fact); err != nil {
		t.Fatal(err)
	}

	ok, err := s.Delete(fact.ID)
	if err != nil {
		t.Fatalf("Delete failed: %v", err)
	}
	if !ok {
		t.Error("expected Delete to return true for existing fact")
	}

	ok, err = s.Delete(fact.ID)
	if err != nil {
		t.Fatalf("second Delete failed: %v", err)
	}
	if ok {
		t.Error("expected Delete to return false for non-existing fact")
	}

	// Verify fact is gone
	got, err := s.Get(fact.ID)
	if err != nil {
		t.Fatalf("Get after delete failed: %v", err)
	}
	if got != nil {
		t.Error("expected nil after delete")
	}
}

func TestAll_ReturnsInOrder(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 5; i++ {
		fact := types.Fact{
			ID:        types.FactID("id-" + string(rune('a'+i))),
			Content:   "content " + string(rune('a'+i)),
			Source:    types.SourceUser,
			Timestamp: time.Date(2024, 1, 1+i, 0, 0, 0, 0, time.UTC),
			Metadata:  make(map[string]string),
		}
		if err := s.Add(fact); err != nil {
			t.Fatal(err)
		}
	}

	all, err := s.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 5 {
		t.Fatalf("expected 5 facts, got %d", len(all))
	}

	// Check they come back in timestamp order (since created_at is approx same, timestamp breaks ties)
	for i := 1; i < len(all); i++ {
		if all[i].Timestamp.Before(all[i-1].Timestamp) {
			t.Errorf("facts not in order: %v before %v", all[i].Timestamp, all[i-1].Timestamp)
		}
	}
}

func TestAllTimestamps_MatchesAllButOmitsContent(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 5; i++ {
		fact := types.Fact{
			ID:        types.FactID("id-" + string(rune('a'+i))),
			Content:   "content " + string(rune('a'+i)),
			Source:    types.SourceUser,
			Timestamp: time.Date(2024, 1, 1+i, 0, 0, 0, 0, time.UTC),
			Metadata:  make(map[string]string),
		}
		if err := s.Add(fact); err != nil {
			t.Fatal(err)
		}
	}

	all, err := s.All()
	if err != nil {
		t.Fatal(err)
	}
	ids, timestamps, err := s.AllTimestamps()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != len(all) || len(timestamps) != len(all) {
		t.Fatalf("AllTimestamps returned %d ids / %d timestamps, want %d (matching All)", len(ids), len(timestamps), len(all))
	}
	// Same ordering and values as All(), just without content.
	for i, f := range all {
		if ids[i] != f.ID {
			t.Errorf("id[%d] = %q, want %q", i, ids[i], f.ID)
		}
		if !timestamps[i].Equal(f.Timestamp) {
			t.Errorf("timestamp[%d] = %v, want %v", i, timestamps[i], f.Timestamp)
		}
	}
}

func TestAllTimestamps_Empty(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ids, timestamps, err := s.AllTimestamps()
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 0 || len(timestamps) != 0 {
		t.Errorf("expected empty results on empty store, got %d ids, %d timestamps", len(ids), len(timestamps))
	}
}

func TestGetMany_PreservesOrder(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ids := []types.FactID{"c", "a", "b"}
	for _, id := range []types.FactID{"a", "b", "c"} {
		fact := types.Fact{
			ID:        id,
			Content:   "content " + string(id),
			Source:    types.SourceUser,
			Timestamp: time.Now(),
			Metadata:  make(map[string]string),
		}
		if err := s.Add(fact); err != nil {
			t.Fatal(err)
		}
	}

	facts, err := s.GetMany(ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 3 {
		t.Fatalf("expected 3 facts, got %d", len(facts))
	}

	// Should be in requested order: c, a, b
	for i, id := range ids {
		if facts[i].ID != id {
			t.Errorf("position %d: expected ID %q, got %q", i, id, facts[i].ID)
		}
	}
}

func TestGetMany_Empty(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	facts, err := s.GetMany(nil)
	if err != nil {
		t.Fatal(err)
	}
	if facts != nil {
		t.Errorf("expected nil for empty input, got %v", facts)
	}
}

func TestLen_Accurate(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	n, err := s.Len()
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("expected 0, got %d", n)
	}

	for i := 0; i < 3; i++ {
		if err := s.Add(types.NewFact("fact", types.SourceUser)); err != nil {
			t.Fatal(err)
		}
	}

	n, err = s.Len()
	if err != nil {
		t.Fatal(err)
	}
	if n != 3 {
		t.Errorf("expected 3, got %d", n)
	}
}

func TestStats_BySource(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	for i := 0; i < 3; i++ {
		if err := s.Add(types.NewFact("user msg", types.SourceUser)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		if err := s.Add(types.NewFact("llm msg", types.SourceLLM)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Add(types.NewFact("tool msg", types.SourceTool)); err != nil {
		t.Fatal(err)
	}

	stats, err := s.Stats("")
	if err != nil {
		t.Fatal(err)
	}
	if stats[types.SourceUser] != 3 {
		t.Errorf("expected 3 user, got %d", stats[types.SourceUser])
	}
	if stats[types.SourceLLM] != 2 {
		t.Errorf("expected 2 llm, got %d", stats[types.SourceLLM])
	}
	if stats[types.SourceTool] != 1 {
		t.Errorf("expected 1 tool, got %d", stats[types.SourceTool])
	}
}

func TestTimestampParsing_RFC3339(t *testing.T) {
	ts, err := parseTimestamp("2024-06-15T10:30:00Z")
	if err != nil {
		t.Fatalf("failed to parse RFC3339: %v", err)
	}
	if ts.Year() != 2024 || ts.Month() != 6 || ts.Day() != 15 {
		t.Errorf("unexpected date: %v", ts)
	}
}

func TestTimestampParsing_RFC3339Nano(t *testing.T) {
	ts, err := parseTimestamp("2024-06-15T10:30:00.123456789Z")
	if err != nil {
		t.Fatalf("failed to parse RFC3339Nano: %v", err)
	}
	if ts.Nanosecond() != 123456789 {
		t.Errorf("expected nanoseconds 123456789, got %d", ts.Nanosecond())
	}
}

func TestTimestampParsing_PythonNaiveISO(t *testing.T) {
	ts, err := parseTimestamp("2024-06-15T10:30:00")
	if err != nil {
		t.Fatalf("failed to parse Python naive ISO: %v", err)
	}
	if ts.Year() != 2024 {
		t.Errorf("unexpected year: %d", ts.Year())
	}
}

func TestTimestampParsing_PythonNaiveISO_Microseconds(t *testing.T) {
	ts, err := parseTimestamp("2024-06-15T10:30:00.123456")
	if err != nil {
		t.Fatalf("failed to parse Python ISO with microseconds: %v", err)
	}
	if ts.Year() != 2024 {
		t.Errorf("unexpected year: %d", ts.Year())
	}
}

// SQLite's datetime() writes a space separator and no zone, which
// SQLite itself reads as UTC; so must parseTimestamp.
func TestTimestampParsing_SQLiteDatetime(t *testing.T) {
	for raw, want := range map[string]time.Time{
		"2025-03-03 10:00:00":     time.Date(2025, 3, 3, 10, 0, 0, 0, time.UTC),
		"2025-03-03 10:00:00.250": time.Date(2025, 3, 3, 10, 0, 0, 250000000, time.UTC),
	} {
		got, err := parseTimestamp(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw, err)
		}
		if !got.Equal(want) {
			t.Errorf("parse %q = %v, want %v", raw, got, want)
		}
	}
}

func TestTimestampParsing_Invalid(t *testing.T) {
	_, err := parseTimestamp("not-a-timestamp")
	if err == nil {
		t.Error("expected error for invalid timestamp")
	}
}

func TestGet_NotFound(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	got, err := s.Get("nonexistent")
	if err != nil {
		t.Fatal(err)
	}
	if got != nil {
		t.Error("expected nil for non-existing fact")
	}
}

func TestPath(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	if s.Path() != dir {
		t.Errorf("Path() = %q, want %q", s.Path(), dir)
	}
}

func TestAdd_NilMetadata(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	fact := types.Fact{
		ID:        "nil-meta",
		Content:   "no metadata",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		Metadata:  nil,
	}

	if err := s.Add(fact); err != nil {
		t.Fatalf("Add with nil metadata failed: %v", err)
	}

	got, err := s.Get("nil-meta")
	if err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("expected non-nil fact")
	}
	if got.Metadata == nil {
		t.Error("expected non-nil metadata after retrieval (should be initialized)")
	}
}

// TestUserStats_PerClientRows pins the dashboard "Users" table fix: a single
// user who writes from multiple clients gets one row per (user, agent), and a
// dominant client is never hidden behind an alphabetically-later minority one.
// Pre-fix, UserStats grouped by user alone and labeled the agent with
// MAX(caller_agent), so a user with many claude-code facts and a handful of
// stale "opencode" facts was mislabeled "opencode" (o > c lexically).
func TestUserStats_PerClientRows(t *testing.T) {
	dir := tempDir(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	add := func(id, agent string, when time.Time) {
		t.Helper()
		if err := s.Add(types.Fact{
			ID:          types.FactID(id),
			Content:     "some content",
			Source:      types.SourceUser,
			Timestamp:   when,
			CallerUser:  "sparks@sandcircle",
			CallerAgent: agent,
		}); err != nil {
			t.Fatalf("Add %s: %v", id, err)
		}
	}

	// Dominant, recently-active client...
	for i := 0; i < 5; i++ {
		add(fmt.Sprintf("cc-%d", i), "claude-code", base.AddDate(0, 0, 100+i))
	}
	// ...and a stale minority whose name sorts alphabetically last.
	add("oc-0", "opencode", base)

	stats, err := s.UserStats("")
	if err != nil {
		t.Fatalf("UserStats: %v", err)
	}

	byAgent := map[string]UserStat{}
	for _, st := range stats {
		if st.CallerUser == "sparks@sandcircle" {
			byAgent[st.CallerAgent] = st
		}
	}
	if len(byAgent) != 2 {
		t.Fatalf("expected 2 client rows for the user, got %d: %+v", len(byAgent), stats)
	}

	cc, ok := byAgent["claude-code"]
	if !ok {
		t.Fatal("missing claude-code row (the pre-fix MAX(caller_agent) bug hid it behind opencode)")
	}
	if cc.FactCount != 5 {
		t.Errorf("claude-code FactCount = %d, want 5", cc.FactCount)
	}

	oc, ok := byAgent["opencode"]
	if !ok {
		t.Fatal("missing opencode row")
	}
	if oc.FactCount != 1 {
		t.Errorf("opencode FactCount = %d, want 1", oc.FactCount)
	}

	// The dominant client must carry the more recent last-active.
	if cc.LastActive <= oc.LastActive {
		t.Errorf("claude-code last-active %q should be later than opencode %q", cc.LastActive, oc.LastActive)
	}
}
