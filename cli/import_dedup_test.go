package cli

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// storedContents returns the content of every fact in the active store.
func storedContents(t *testing.T) []string {
	t.Helper()
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, f := range all {
		out = append(out, f.Content)
	}
	sort.Strings(out)
	return out
}

// Importing a Claude session the hooks captured live must not store its
// turns a second time. The hooks save different text and a different
// timestamp for the same turn, so the content hash alone never matched.
func TestRunImportClaude_SkipsTurnsHooksCaptured(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "shmem"))

	const sid = "6f1c9a52-0000-4000-8000-000000000001"
	dir := filepath.Join(home, ".claude", "projects", "-home-user-repos-alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Turn 1 predates the hooks; turn 2 the hooks captured; turn 3 came
	// after the hooks stopped.
	writeJSONL(t, filepath.Join(dir, sid+".jsonl"),
		makeUserRecord("Before hooks: what does the importer do?", "2026-03-01T10:00:00.000Z"),
		makeAssistantRecord("Before hooks: it parses transcripts into facts.", "2026-03-01T10:00:05.000Z"),
		makeUserRecord("During hooks: run the test suite please", "2026-03-01T10:05:00.000Z"),
		makeAssistantRecord("During hooks: all tests pass on this branch.", "2026-03-01T10:05:30.000Z"),
		makeUserRecord("After hooks: anything else left to do?", "2026-03-01T10:20:00.000Z"),
		makeAssistantRecord("After hooks: nothing else, the work is done.", "2026-03-01T10:20:05.000Z"),
	)

	// The live captures: local-offset capture times a moment after the
	// transcript's, and the user prompt carries reply context the
	// importer never adds.
	pst := time.FixedZone("PST", -8*3600)
	live := []types.Fact{
		{Content: "During hooks: run the test suite please\n\n[replying to the assistant: …]", Source: types.SourceUser,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 0, 400e6, pst)},
		{Content: "[Bash] go test ./...\nok", Source: types.SourceTool,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 20, 0, pst)},
		{Content: "During hooks: all tests pass on this branch.", Source: types.SourceLLM,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 31, 0, pst)},
	}
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range live {
		f.ID = types.NewFactID()
		f.CallerAgent = "claude-code"
		f.Metadata = map[string]string{"session_id": sid}
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	if err := memDB.Save(); err != nil {
		t.Fatal(err)
	}
	memDB.Close()

	if err := runImportClaude("", time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	got := storedContents(t)
	want := []string{
		"After hooks: anything else left to do?",
		"After hooks: nothing else, the work is done.",
		"Before hooks: it parses transcripts into facts.",
		"Before hooks: what does the importer do?",
		"During hooks: all tests pass on this branch.",
		"During hooks: run the test suite please\n\n[replying to the assistant: …]",
		"[Bash] go test ./...\nok",
	}
	if len(got) != len(want) {
		t.Fatalf("after first import: %d facts, want %d:\n%q", len(got), len(want), got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("after first import, fact %d = %q, want %q", i, got[i], want[i])
		}
	}

	// A second import adds nothing.
	if err := runImportClaude("", time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	if again := storedContents(t); len(again) != len(want) {
		t.Fatalf("after second import: %d facts, want %d:\n%q", len(again), len(want), again)
	}
}

// Real repeats stay separate events: the same text at another time in a
// session the store has not seen is imported.
func TestImportDedup_KeepsRepeatsOutsideCoveredSpan(t *testing.T) {
	d := newImportDedup()
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	f := types.Fact{Content: "ok", Timestamp: t0, Metadata: map[string]string{"session_id": "s"}}
	if d.seen(f) {
		t.Fatal("first fact seen")
	}
	f.Timestamp = t0.Add(time.Minute)
	if d.seen(f) {
		t.Fatal("repeat at another time seen as a duplicate")
	}
	f.Timestamp = t0
	if !d.seen(f) {
		t.Fatal("same content and time not seen")
	}
}

// A session span reaches back liveCaptureSlack from a live capture, but
// not from an imported fact, whose timestamp is the transcript's own.
func TestLoadImportDedup_SessionSpans(t *testing.T) {
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "shmem"))
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for _, f := range []types.Fact{
		{Content: "live capture", Timestamp: t0, Metadata: map[string]string{"session_id": "live"}},
		{Content: "imported turn", Timestamp: t0, Metadata: map[string]string{"session_id": "imp", "imported_from": "claude"}},
		{Content: "later imported turn", Timestamp: t0.Add(time.Hour), Metadata: map[string]string{"session_id": "imp", "imported_from": "claude"}},
	} {
		f.ID = types.NewFactID()
		f.Source = types.SourceUser
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	d, err := loadImportDedup(memDB)
	if err != nil {
		t.Fatal(err)
	}
	at := func(sid string, ts time.Time) types.Fact {
		return types.Fact{Content: "new text", Timestamp: ts, Metadata: map[string]string{"session_id": sid}}
	}
	cases := []struct {
		name string
		f    types.Fact
		want bool
	}{
		{"live, within slack before", at("live", t0.Add(-30*time.Second)), true},
		{"live, before slack", at("live", t0.Add(-2*time.Minute)), false},
		{"live, after last capture", at("live", t0.Add(time.Second)), false},
		{"imported, before first", at("imp", t0.Add(-30*time.Second)), false},
		{"imported, between", at("imp", t0.Add(30*time.Minute)), true},
		{"imported, after last", at("imp", t0.Add(time.Hour+time.Second)), false},
		{"other session", at("other", t0), false},
	}
	for _, c := range cases {
		if got := d.seen(c.f); got != c.want {
			t.Errorf("%s: seen = %v, want %v", c.name, got, c.want)
		}
	}
}
