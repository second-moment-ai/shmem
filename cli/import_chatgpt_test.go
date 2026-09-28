package cli

// Tests for the ChatGPT export importer.
//
// All tests run against the checked-in fixture at
// cli/testdata/chatgpt/sample-export.zip (built by scripts/make-chatgpt-
// fixture.py — but the zip itself is the source of truth and is shipped in
// the repo so we don't depend on a Python toolchain at test time).
//
// The fixture contains three conversations:
//
//  1. "Go service structure" — has a forked thread. The current_node points
//     at the kept branch; the abandoned branch's messages contain marker
//     strings that MUST NOT appear in imported facts.
//  2. "UI feedback" — has one user turn with content_type="multimodal_text"
//     (image) followed by a text turn and an assistant reply. The multimodal
//     turn must be counted as a skipped non-text turn but not crash.
//  3. "Brew packaging" — has a system-author message that MUST be filtered.

import (
	"archive/zip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sampleExportPath returns the absolute path to the shipped fixture zip.
func sampleExportPath(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Join(wd, "testdata", "chatgpt", "sample-export.zip")
}

// scratchRoot points HOME and SHMEM_ROOT at a fresh temp dir so importer
// runs never touch the maintainer's real ~/.shmem.
func scratchRoot(t *testing.T) string {
	t.Helper()
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("SHMEM_ROOT", filepath.Join(tmp, ".shmem"))
	return tmp
}

// loadFixtureConversations is a test-side helper to assert the shipped
// fixture's invariants (3 conversations) hold — if a future format change
// invalidates the fixture, these tests fail loudly.
func loadFixtureConversations(t *testing.T) []*chatGPTConversation {
	t.Helper()
	convos, err := readChatGPTConversations(sampleExportPath(t))
	if err != nil {
		t.Fatalf("readChatGPTConversations: %v", err)
	}
	if len(convos) != 3 {
		t.Fatalf("fixture expected 3 conversations, got %d", len(convos))
	}
	return convos
}

// ---------------------------------------------------------------------------
// Probe.
// ---------------------------------------------------------------------------

func TestProbeChatGPT_OldNameMatched(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	// Old canonical name.
	if err := os.WriteFile(filepath.Join(downloads, "chat-data-2026-06.zip"), []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	got := probeChatGPT(home)
	if got == nil {
		t.Fatal("expected probe, got nil")
	}
	if got.hint != "shmem import --from chatgpt" {
		t.Errorf("hint = %q", got.hint)
	}
	if !strings.Contains(got.summary, "1 zip") {
		t.Errorf("summary = %q, want contains '1 zip'", got.summary)
	}
}

func TestProbeChatGPT_NewNameMatched(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	// New canonical name (verified against a real 2026 export).
	if err := os.WriteFile(filepath.Join(downloads, "data-abc-123-def-batch-0000.zip"), []byte{}, 0600); err != nil {
		t.Fatal(err)
	}
	got := probeChatGPT(home)
	if got == nil {
		t.Fatal("expected probe, got nil")
	}
	if !strings.Contains(got.summary, "1 zip") {
		t.Errorf("summary = %q", got.summary)
	}
}

func TestProbeChatGPT_NoMatchesReturnsNil(t *testing.T) {
	home := scratchRoot(t)
	// No Downloads dir at all.
	if got := probeChatGPT(home); got != nil {
		t.Errorf("expected nil, got %+v", got)
	}
}

// ---------------------------------------------------------------------------
// Auto-detect.
// ---------------------------------------------------------------------------

func TestAutoDetectChatGPTZip_FromDownloads(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	// Plant the real fixture under the canonical name so the importer's
	// content-check confirms it as a ChatGPT export.
	data, err := os.ReadFile(sampleExportPath(t))
	if err != nil {
		t.Fatal(err)
	}
	plant := filepath.Join(downloads, "chat-data-2026-06.zip")
	if err := os.WriteFile(plant, data, 0600); err != nil {
		t.Fatal(err)
	}
	got, err := autoDetectChatGPTZip()
	if err != nil {
		t.Fatalf("autoDetectChatGPTZip: %v", err)
	}
	if got != plant {
		t.Errorf("got %q, want %q", got, plant)
	}
}

func TestAutoDetectChatGPTZip_AmbiguousMultipleZips(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sampleExportPath(t))
	if err != nil {
		t.Fatal(err)
	}
	p1 := filepath.Join(downloads, "chat-data-2026-01.zip")
	p2 := filepath.Join(downloads, "chat-data-2026-06.zip")
	if err := os.WriteFile(p1, data, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p2, data, 0600); err != nil {
		t.Fatal(err)
	}

	_, err = autoDetectChatGPTZip()
	if err == nil {
		t.Fatal("expected error on multiple matches, got nil")
	}
	if !strings.Contains(err.Error(), "multiple") {
		t.Errorf("expected 'multiple' in error, got %q", err)
	}
	// Both paths must be listed in the error so the user can pick one.
	if !strings.Contains(err.Error(), p1) || !strings.Contains(err.Error(), p2) {
		t.Errorf("expected both paths in error, got %q", err)
	}
}

func TestAutoDetectChatGPTZip_NoneFound(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	_, err := autoDetectChatGPTZip()
	if err == nil {
		t.Fatal("expected error when no exports present, got nil")
	}
	if !strings.Contains(err.Error(), "no ChatGPT export") {
		t.Errorf("expected 'no ChatGPT export' in error, got %q", err)
	}
	if !strings.Contains(err.Error(), "chat.openai.com") {
		t.Errorf("expected export hint in error, got %q", err)
	}
}

func TestAutoDetectChatGPTZip_IgnoresUnrelatedDataZips(t *testing.T) {
	// A zip whose name matches data-*-batch-*.zip but which doesn't contain
	// conversations.json must NOT be picked up.
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(downloads, "data-other-tool-1234-deadbeef-batch-0000.zip")
	// Empty file is enough — zip.OpenReader fails which the importer treats
	// as "not a ChatGPT export".
	if err := os.WriteFile(bad, []byte("not a zip"), 0600); err != nil {
		t.Fatal(err)
	}
	_, err := autoDetectChatGPTZip()
	if err == nil {
		t.Fatal("expected error when only unrelated zip present")
	}
	if !strings.Contains(err.Error(), "no ChatGPT export") {
		t.Errorf("expected 'no ChatGPT export' error, got %q", err)
	}
}

// ---------------------------------------------------------------------------
// Parsing.
// ---------------------------------------------------------------------------

func TestImportChatGPT_BasicConversation(t *testing.T) {
	convos := loadFixtureConversations(t)
	// Find the "Brew packaging" linear convo (3rd, no fork, no skip).
	var convo *chatGPTConversation
	for _, c := range convos {
		if c.Title == "Brew packaging" {
			convo = c
			break
		}
	}
	if convo == nil {
		t.Fatal("fixture missing 'Brew packaging' conversation")
	}

	facts, skippedNonText, skippedSystemTool := convertChatGPTConversation(
		convo, time.Time{}, "test@machine", &ignore.Matcher{})
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (1 user + 1 assistant), got %d", len(facts))
	}
	if skippedNonText != 0 {
		t.Errorf("expected 0 non-text skips, got %d", skippedNonText)
	}
	if skippedSystemTool != 1 {
		t.Errorf("expected 1 system skip, got %d", skippedSystemTool)
	}
	// Order: user then assistant.
	if facts[0].Source != types.SourceUser {
		t.Errorf("facts[0] source = %s, want user", facts[0].Source)
	}
	if facts[1].Source != types.SourceLLM {
		t.Errorf("facts[1] source = %s, want llm", facts[1].Source)
	}
	// Stamps.
	for i, f := range facts {
		if f.CallerAgent != "chatgpt" {
			t.Errorf("facts[%d].CallerAgent = %q, want chatgpt", i, f.CallerAgent)
		}
		if f.CallerUser != "test@machine" {
			t.Errorf("facts[%d].CallerUser = %q, want test@machine", i, f.CallerUser)
		}
		if f.Metadata["imported_from"] != "chatgpt" {
			t.Errorf("facts[%d].Metadata[imported_from] = %q, want chatgpt", i, f.Metadata["imported_from"])
		}
		if f.Metadata["conversation_title"] != "Brew packaging" {
			t.Errorf("facts[%d].Metadata[conversation_title] = %q, want 'Brew packaging'",
				i, f.Metadata["conversation_title"])
		}
		if f.Metadata["conversation_id"] != "convo-3" {
			t.Errorf("facts[%d].Metadata[conversation_id] = %q, want convo-3", i, f.Metadata["conversation_id"])
		}
	}
	// Timestamps come from create_time, not synthetic. user→1700200010,
	// assistant→1700200020.
	if facts[0].Timestamp.Unix() != 1700200010 {
		t.Errorf("facts[0].Timestamp = %v, want unix=1700200010", facts[0].Timestamp)
	}
	if facts[1].Timestamp.Unix() != 1700200020 {
		t.Errorf("facts[1].Timestamp = %v, want unix=1700200020", facts[1].Timestamp)
	}
}

func TestImportChatGPT_HandlesForkedThread(t *testing.T) {
	convos := loadFixtureConversations(t)
	var convo *chatGPTConversation
	for _, c := range convos {
		if c.Title == "Go service structure" {
			convo = c
			break
		}
	}
	if convo == nil {
		t.Fatal("fixture missing 'Go service structure' conversation")
	}

	facts, _, _ := convertChatGPTConversation(
		convo, time.Time{}, "", &ignore.Matcher{})
	// Main thread = u1, a1b, u3, a3 = 4 facts. The abandoned-branch a1 + u2
	// must be absent (they're off the current_node path).
	if len(facts) != 4 {
		t.Fatalf("expected 4 facts on main thread, got %d", len(facts))
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "ABANDONED BRANCH") {
			t.Errorf("abandoned-branch content leaked into facts: %q", f.Content)
		}
	}
	// Spot-check chronological order (root→leaf).
	expectedOrder := []string{
		"How do I structure a Go service",
		"Use cobra for subcommands",
		"Great, what about error handling",
		"Errors in Go are values",
	}
	for i, want := range expectedOrder {
		if !strings.Contains(facts[i].Content, want) {
			t.Errorf("facts[%d].Content = %q, want contains %q",
				i, facts[i].Content, want)
		}
	}
	// Sources alternate user/assistant/user/assistant.
	wantSources := []types.Source{
		types.SourceUser, types.SourceLLM, types.SourceUser, types.SourceLLM,
	}
	for i, want := range wantSources {
		if facts[i].Source != want {
			t.Errorf("facts[%d].Source = %s, want %s", i, facts[i].Source, want)
		}
	}
}

func TestImportChatGPT_SkipsNonText(t *testing.T) {
	convos := loadFixtureConversations(t)
	var convo *chatGPTConversation
	for _, c := range convos {
		if c.Title == "UI feedback" {
			convo = c
			break
		}
	}
	if convo == nil {
		t.Fatal("fixture missing 'UI feedback' conversation")
	}

	facts, skippedNonText, skippedSystemTool := convertChatGPTConversation(
		convo, time.Time{}, "", &ignore.Matcher{})

	// One multimodal_text turn → 1 skipped non-text.
	if skippedNonText != 1 {
		t.Errorf("expected 1 non-text skip, got %d", skippedNonText)
	}
	if skippedSystemTool != 0 {
		t.Errorf("expected 0 system/tool skips, got %d", skippedSystemTool)
	}
	// The two text turns (user followup + assistant reply) should both be
	// kept; nothing should crash because of the dropped multimodal turn.
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (text-only), got %d", len(facts))
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "asset_pointer") {
			t.Errorf("multimodal pointer leaked into fact content: %q", f.Content)
		}
	}
}

func TestImportChatGPT_SkipsSystemAndTool(t *testing.T) {
	// "Brew packaging" exercises system; we verify tool here by constructing
	// a synthetic conversation. Both must be silently dropped from facts but
	// reflected in skippedSystemTool.
	convo := &chatGPTConversation{
		Title:          "Tool-laden chat",
		CreateTime:     1700300000.0,
		ConversationID: "synth-1",
		CurrentNode:    "tool-leaf",
		Mapping: map[string]*chatGPTNode{
			"root": {ID: "root", Parent: "", Children: []string{"user-1"}},
			"user-1": {
				ID:       "user-1",
				Parent:   "root",
				Children: []string{"tool-1"},
				Message: &chatGPTMessage{
					Author:     chatGPTAuthor{Role: "user"},
					CreateTime: 1700300001.0,
					Content:    chatGPTContent{ContentType: "text", Parts: marshalParts(t, "Run the linter please.")},
				},
			},
			"tool-1": {
				ID:       "tool-1",
				Parent:   "user-1",
				Children: []string{"tool-leaf"},
				Message: &chatGPTMessage{
					Author:     chatGPTAuthor{Role: "tool"},
					CreateTime: 1700300002.0,
					Content:    chatGPTContent{ContentType: "text", Parts: marshalParts(t, "exit code 0, no issues")},
				},
			},
			"tool-leaf": {
				ID:     "tool-leaf",
				Parent: "tool-1",
				Message: &chatGPTMessage{
					Author:     chatGPTAuthor{Role: "assistant"},
					CreateTime: 1700300003.0,
					Content:    chatGPTContent{ContentType: "text", Parts: marshalParts(t, "Linter passed cleanly with no warnings.")},
				},
			},
		},
	}

	facts, _, skippedSystemTool := convertChatGPTConversation(
		convo, time.Time{}, "", &ignore.Matcher{})
	if skippedSystemTool != 1 {
		t.Errorf("expected 1 tool skip, got %d", skippedSystemTool)
	}
	// 1 user + 1 assistant; the tool turn should be dropped.
	if len(facts) != 2 {
		t.Fatalf("expected 2 facts (user + assistant), got %d", len(facts))
	}
	for _, f := range facts {
		if strings.Contains(f.Content, "exit code 0") {
			t.Errorf("tool content leaked into facts: %q", f.Content)
		}
	}
}

// marshalParts is a test helper: ChatGPT's `parts` is []json.RawMessage, and
// each element is itself a JSON-encoded string. This wraps plain Go strings
// into the on-disk shape.
func marshalParts(t *testing.T, parts ...string) []json.RawMessage {
	t.Helper()
	out := make([]json.RawMessage, 0, len(parts))
	for _, p := range parts {
		raw, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, raw)
	}
	return out
}

func TestImportChatGPT_SinceFilterDropsOldMessages(t *testing.T) {
	convos := loadFixtureConversations(t)
	// "Go service structure" runs from ~1700000001 to ~1700000030. A since
	// filter at 1700000020 should drop u1/a1b/u3 but keep a3.
	var convo *chatGPTConversation
	for _, c := range convos {
		if c.Title == "Go service structure" {
			convo = c
			break
		}
	}
	if convo == nil {
		t.Fatal("fixture missing 'Go service structure' conversation")
	}
	since := time.Unix(1700000025, 0).UTC()
	facts, _, _ := convertChatGPTConversation(convo, since, "", &ignore.Matcher{})
	if len(facts) != 1 {
		t.Fatalf("expected 1 fact after since-filter, got %d", len(facts))
	}
	if !strings.Contains(facts[0].Content, "Errors in Go") {
		t.Errorf("unexpected fact survived since-filter: %q", facts[0].Content)
	}
}

// ---------------------------------------------------------------------------
// Full-flow integration tests against the fixture.
// ---------------------------------------------------------------------------

func TestImportChatGPT_AutoDetectInDownloads(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sampleExportPath(t))
	if err != nil {
		t.Fatal(err)
	}
	planted := filepath.Join(downloads, "chat-data-test.zip")
	if err := os.WriteFile(planted, data, 0600); err != nil {
		t.Fatal(err)
	}

	withSilencedStderr(t, func() {
		if err := runImportChatGPT("", time.Time{}, false, "chatgpt-target"); err != nil {
			t.Fatalf("runImportChatGPT auto-detect: %v", err)
		}
	})

	count := unifiedDBProjectCount(t, "chatgpt-target")
	if count == 0 {
		t.Fatalf("expected facts to land in chatgpt-target, got 0")
	}
}

func TestImportChatGPT_AmbiguousMultipleZips(t *testing.T) {
	home := scratchRoot(t)
	downloads := filepath.Join(home, "Downloads")
	if err := os.MkdirAll(downloads, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(sampleExportPath(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"chat-data-jan.zip", "chat-data-jun.zip"} {
		if err := os.WriteFile(filepath.Join(downloads, name), data, 0600); err != nil {
			t.Fatal(err)
		}
	}

	var runErr error
	withSilencedStderr(t, func() {
		runErr = runImportChatGPT("", time.Time{}, false, "")
	})
	if runErr == nil {
		t.Fatal("expected error with multiple candidate zips")
	}
	if !strings.Contains(runErr.Error(), "multiple") {
		t.Errorf("expected 'multiple' in error, got %q", runErr)
	}
}

func TestImportChatGPT_DryRun(t *testing.T) {
	tmp := scratchRoot(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	origStderr := os.Stderr
	os.Stderr = w
	defer func() { os.Stderr = origStderr }()

	outputCh := make(chan string, 1)
	go func() {
		var sb strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				sb.Write(buf[:n])
			}
			if err != nil {
				outputCh <- sb.String()
				return
			}
		}
	}()

	runErr := runImportChatGPT(sampleExportPath(t), time.Time{}, true, "chatgpt-dry")
	w.Close()
	output := <-outputCh
	if runErr != nil {
		t.Fatalf("runImportChatGPT (dry run): %v", runErr)
	}

	if !strings.Contains(output, "Dry run") {
		t.Errorf("expected 'Dry run' in output, got:\n%s", output)
	}
	if !strings.Contains(output, "would import") {
		t.Errorf("expected 'would import' in output, got:\n%s", output)
	}
	// Dry run must NOT have created any project state on disk.
	if _, err := os.Stat(filepath.Join(tmp, ".shmem", "projects", "chatgpt-dry")); err == nil {
		t.Errorf("dry run should not have created the project directory")
	}
	// And no unified DB rows for chatgpt-dry.
	if got := unifiedDBProjectCount(t, "chatgpt-dry"); got != 0 {
		t.Errorf("dry run should not have inserted facts, got %d", got)
	}
}

func TestImportChatGPT_DedupOnRerun(t *testing.T) {
	_ = scratchRoot(t)
	zipPath := sampleExportPath(t)

	withSilencedStderr(t, func() {
		if err := runImportChatGPT(zipPath, time.Time{}, false, "chatgpt-dedupe"); err != nil {
			t.Fatalf("first import: %v", err)
		}
	})
	count1 := unifiedDBProjectCount(t, "chatgpt-dedupe")
	if count1 == 0 {
		t.Fatalf("expected facts to land on first import, got 0")
	}

	withSilencedStderr(t, func() {
		if err := runImportChatGPT(zipPath, time.Time{}, false, "chatgpt-dedupe"); err != nil {
			t.Fatalf("second import: %v", err)
		}
	})
	count2 := unifiedDBProjectCount(t, "chatgpt-dedupe")
	if count2 != count1 {
		t.Errorf("expected dedup on re-import: count1=%d count2=%d", count1, count2)
	}
}

// ---------------------------------------------------------------------------
// Error paths.
// ---------------------------------------------------------------------------

func TestImportChatGPT_ZipMissingConversationsJSON(t *testing.T) {
	_ = scratchRoot(t)
	// Build a zip that has only users.json — confirm we error clearly.
	tmpZip := filepath.Join(t.TempDir(), "wrong.zip")
	if err := writeMinimalZip(t, tmpZip, map[string]string{"users.json": "{}"}); err != nil {
		t.Fatal(err)
	}
	err := runImportChatGPT(tmpZip, time.Time{}, false, "")
	if err == nil {
		t.Fatal("expected error for zip without conversations.json")
	}
	if !strings.Contains(err.Error(), "conversations.json") {
		t.Errorf("expected 'conversations.json' in error, got %q", err)
	}
}

// writeMinimalZip writes a zip with the given (name → content) entries.
func writeMinimalZip(t *testing.T, path string, files map[string]string) error {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	zw := zip.NewWriter(f)
	for name, body := range files {
		w, err := zw.Create(name)
		if err != nil {
			return err
		}
		if _, err := w.Write([]byte(body)); err != nil {
			return err
		}
	}
	return zw.Close()
}

// ---------------------------------------------------------------------------
// Use the importersByHint dispatch table to confirm chatgpt is auto-runnable.
// ---------------------------------------------------------------------------

func TestImportersByHint_ChatGPTPresent(t *testing.T) {
	if _, ok := importersByHint["shmem import --from chatgpt"]; !ok {
		t.Error("importersByHint missing 'shmem import --from chatgpt' — --auto will skip the source")
	}
}

// Resolve-project covers the explicit-target-project path; the no-target
// case is covered by the per-flow tests above.
func TestImportChatGPT_RespectsTargetProject(t *testing.T) {
	_ = scratchRoot(t)
	zipPath := sampleExportPath(t)
	const proj = "chatgpt-explicit-target"
	withSilencedStderr(t, func() {
		if err := runImportChatGPT(zipPath, time.Time{}, false, proj); err != nil {
			t.Fatalf("import: %v", err)
		}
	})
	if got := unifiedDBProjectCount(t, proj); got == 0 {
		t.Errorf("expected facts in %q, got 0", proj)
	}
	// Sanity: a different project name should still be empty.
	if got := unifiedDBProjectCount(t, "some-other"); got != 0 {
		t.Errorf("expected 0 facts in 'some-other', got %d", got)
	}
}

// Quick sanity that the default-project fallback works when no target is
// passed and the cwd has no .shmem/project marker upward.
func TestImportChatGPT_DefaultsToDefaultProject(t *testing.T) {
	// Resolve the fixture path BEFORE chdir, since sampleExportPath is
	// cwd-relative.
	zipPath := sampleExportPath(t)
	tmp := scratchRoot(t)

	origDir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(tmp); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = os.Chdir(origDir) }()

	withSilencedStderr(t, func() {
		if err := runImportChatGPT(zipPath, time.Time{}, false, ""); err != nil {
			t.Fatalf("import: %v", err)
		}
	})

	// ResolveProjectTag falls back through SHMEM_DEFAULT_PROJECT to the
	// bare default — the contract we pin is that facts land somewhere
	// reachable and the project name passes validation.
	resolved := projects.ResolveProjectTag()
	if resolved == "" {
		resolved = "default"
	}
	if got := unifiedDBProjectCount(t, resolved); got == 0 {
		t.Errorf("expected facts in %q, got 0", resolved)
	}
}
