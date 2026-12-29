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
	// Turn 1 predates the hooks; turn 2 the hooks captured, except the
	// message between tool calls (the Stop hook saves only the last one)
	// and a rerun of the same command whose capture failed; turn 3 came
	// after the hooks stopped.
	writeJSONL(t, filepath.Join(dir, sid+".jsonl"),
		makeUserRecord("Before hooks: what does the importer do?", "2026-03-01T10:00:00.000Z"),
		makeAssistantRecord("Before hooks: it parses transcripts into facts.", "2026-03-01T10:00:05.000Z"),
		makeUserRecord("During hooks: run the test suite please", "2026-03-01T10:05:00.000Z"),
		makeAssistantRecord("During hooks: running the suite now, one moment.", "2026-03-01T10:05:02.000Z"),
		makeToolUseRecord("Bash", map[string]any{"command": "go test ./..."}, "2026-03-01T10:05:03.000Z"),
		makeAssistantRecord("During hooks: all tests pass on this branch.", "2026-03-01T10:05:30.000Z"),
		makeToolUseRecord("Bash", map[string]any{"command": "go test ./..."}, "2026-03-01T10:06:00.000Z"),
		makeUserRecord("After hooks: anything else left to do?", "2026-03-01T10:20:00.000Z"),
		makeAssistantRecord("After hooks: nothing else, the work is done.", "2026-03-01T10:20:05.000Z"),
	)

	// The live captures: local-offset capture times a moment after the
	// transcript's, the user prompt carries reply context and the tool
	// call its output, neither of which the importer adds. A remember
	// call through MCP carries the session id too.
	pst := time.FixedZone("PST", -8*3600)
	live := []types.Fact{
		{Content: "During hooks: run the test suite please\n\n[replying to the assistant: …]", Source: types.SourceUser,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 0, 400e6, pst)},
		{Content: "[Bash] go test ./...\nok", Source: types.SourceTool,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 20, 0, pst)},
		{Content: "During hooks: all tests pass on this branch.", Source: types.SourceLLM,
			Timestamp: time.Date(2026, 3, 1, 2, 5, 31, 0, pst)},
		{Content: "Remember: the suite takes twenty seconds.", Source: types.SourceUser,
			Timestamp: time.Date(2026, 3, 1, 2, 30, 0, 0, pst)},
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
		"During hooks: running the suite now, one moment.",
		"Remember: the suite takes twenty seconds.",
		"[Bash] go test ./...",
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
func TestImportDedup_KeepsRepeats(t *testing.T) {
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

// A stored fact matches an imported one only for the same session and
// source, text that is the imported text or extends it by a line, and a
// time within sameTurnWindow; and it matches one imported fact at most.
func TestImportDedup_SameTurn(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	fact := func(sid string, src types.Source, content string, ts time.Time) types.Fact {
		return types.Fact{Content: content, Source: src, Timestamp: ts, Metadata: map[string]string{"session_id": sid}}
	}
	cases := []struct {
		name string
		f    types.Fact
		want bool
	}{
		{"tool call with output", fact("s", types.SourceTool, "[Bash] ls", t0), true},
		{"prompt with reply context", fact("s", types.SourceUser, "go ahead", t0), true},
		{"same text, other session", fact("other", types.SourceTool, "[Bash] ls", t0), false},
		{"same text, other source", fact("s", types.SourceLLM, "[Bash] ls", t0), false},
		{"prefix without a line break", fact("s", types.SourceTool, "[Bash] l", t0), false},
		{"outside the window", fact("s", types.SourceLLM, "done", t0.Add(-sameTurnWindow-time.Second)), false},
	}
	for _, c := range cases {
		d := newImportDedup()
		d.sessions["s"] = []*storedTurn{
			{content: "[Bash] ls\nREADME.md", source: types.SourceTool, ts: t0.Add(5 * time.Second)},
			{content: "go ahead\n\n[replying to the assistant: …]", source: types.SourceUser, ts: t0},
			{content: "done", source: types.SourceLLM, ts: t0},
		}
		if got := d.seen(c.f); got != c.want {
			t.Errorf("%s: seen = %v, want %v", c.name, got, c.want)
		}
	}

	// One stored capture stands for one imported fact: a rerun of the same
	// command in the window comes in.
	d := newImportDedup()
	d.sessions["s"] = []*storedTurn{{content: "[Bash] ls\nREADME.md", source: types.SourceTool, ts: t0}}
	if !d.seen(fact("s", types.SourceTool, "[Bash] ls", t0)) {
		t.Fatal("captured call not seen")
	}
	if d.seen(fact("s", types.SourceTool, "[Bash] ls", t0.Add(time.Minute))) {
		t.Fatal("rerun matched an already-used capture")
	}
}

// Re-importing a session that grew since the last import keeps a real
// repeat: facts an earlier import wrote are matched by hash only, so they
// cannot absorb the same text said again minutes later.
func TestRunImportClaude_ReimportKeepsRepeats(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("SHMEM_ROOT", filepath.Join(t.TempDir(), "shmem"))

	const sid = "6f1c9a52-0000-4000-8000-000000000002"
	dir := filepath.Join(home, ".claude", "projects", "-home-user-repos-alpha")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sid+".jsonl")
	first := []any{
		makeUserRecord("please run the test suite now", "2026-03-01T10:00:00.000Z"),
		makeToolUseRecord("Bash", map[string]any{"command": "go test ./..."}, "2026-03-01T10:00:03.000Z"),
		makeAssistantRecord("The suite passes on this branch.", "2026-03-01T10:00:10.000Z"),
	}
	writeJSONL(t, path, first...)
	if err := runImportClaude("", time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}

	writeJSONL(t, path, append(first,
		makeUserRecord("please run the test suite now", "2026-03-01T10:04:00.000Z"),
		makeToolUseRecord("Bash", map[string]any{"command": "go test ./..."}, "2026-03-01T10:04:03.000Z"),
		makeAssistantRecord("The suite passes on this branch.", "2026-03-01T10:04:10.000Z"),
	)...)
	if err := runImportClaude("", time.Time{}, false, ""); err != nil {
		t.Fatal(err)
	}
	if got := storedContents(t); len(got) != 6 {
		t.Fatalf("after re-import: %d facts, want 6:\n%q", len(got), got)
	}
}

// A fact matched to a live capture still records its hash, so a second
// copy of it in the same run (a resumed session file repeating earlier
// history) is skipped too.
func TestImportDedup_SameTurnRecordsHash(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	d := newImportDedup()
	d.sessions["s"] = []*storedTurn{{content: "[Bash] ls\nREADME.md", source: types.SourceTool, ts: t0}}
	f := types.Fact{Content: "[Bash] ls", Source: types.SourceTool, Timestamp: t0, Metadata: map[string]string{"session_id": "s"}}
	if !d.seen(f) {
		t.Fatal("captured call not seen")
	}
	f.Metadata = map[string]string{"session_id": "resumed"}
	if !d.seen(f) {
		t.Fatal("copy in a resumed session file not seen")
	}
}

// An exact text match wins over a line-prefix one, whatever the times.
func TestImportDedup_PrefersExactMatch(t *testing.T) {
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	exact := &storedTurn{content: "yes", source: types.SourceUser, ts: t0.Add(time.Minute)}
	prefix := &storedTurn{content: "yes\n\n[replying to the assistant: …]", source: types.SourceUser, ts: t0}
	d := newImportDedup()
	d.sessions["s"] = []*storedTurn{prefix, exact}
	if !d.seen(types.Fact{Content: "yes", Source: types.SourceUser, Timestamp: t0, Metadata: map[string]string{"session_id": "s"}}) {
		t.Fatal("not seen")
	}
	if !exact.used || prefix.used {
		t.Fatalf("matched the wrong capture: exact.used=%v prefix.used=%v", exact.used, prefix.used)
	}
}

// What sharing wrote from a session's turns carries the session id, but
// is not one of the turns: it must not keep a real one from importing.
func TestImportDedup_WrittenFactsAreNotTurns(t *testing.T) {
	memDB, err := db.Open(filepath.Join(t.TempDir(), "memory.db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	for content, by := range map[string]string{"captured": "", "redacted copy": "redacted_by", "edited copy": "distilled_from"} {
		meta := map[string]string{"session_id": "s"}
		if by != "" {
			meta[by] = "x"
		}
		if err := memDB.Store.Add(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceLLM, Timestamp: t0, Metadata: meta}); err != nil {
			t.Fatal(err)
		}
	}
	d, err := loadImportDedup(memDB)
	if err != nil {
		t.Fatal(err)
	}
	if turns := d.sessions["s"]; len(turns) != 1 || turns[0].content != "captured" {
		t.Errorf("turns of the session = %d, want only the captured one", len(turns))
	}
}
