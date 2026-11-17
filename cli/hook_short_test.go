package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
)

// Short prompts are often the decisions a session turns on ("no",
// "ship it", "use B"), so the user-message hook saves them; only a
// prompt with nothing left after injected blocks are stripped is skipped.
func TestHookUserMessage_SavesShortPrompts(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "facts")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)

	cwd := t.TempDir()
	prompts := []string{
		"no",
		"ship it",
		"use B",
		"<system-reminder>injected only</system-reminder>",
		"/clear",
	}
	for _, p := range prompts {
		in, _ := json.Marshal(map[string]string{"prompt": p, "session_id": "s1", "cwd": cwd})
		restore := withStdin(t, string(in))
		cmd := newHookUserMessageCmd()
		cmd.SetArgs(nil)
		err := cmd.Execute()
		restore()
		if err != nil {
			t.Fatalf("hook user-message %q: %v", p, err)
		}
	}

	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	facts, err := st.FactsSince(time.Time{}, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, f := range facts {
		got[f.Content] = true
	}
	for _, want := range []string{"no", "ship it", "use B"} {
		if !got[want] {
			t.Errorf("short prompt %q was not saved; saved = %v", want, got)
		}
	}
	if len(facts) != 3 {
		t.Errorf("saved %d facts, want 3 (injected-only and slash prompts skipped): %v", len(facts), got)
	}
}

// A short reply repeated later in a session ("yes" ... "yes") is a second
// decision, not a sibling hook firing for the same event, so dedup must
// let it through once the sibling window has passed.
func TestHookUserMessage_RepeatedShortPromptSavedAfterDedupWindow(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "facts")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "")
	recordSpawns(t)

	cwd := t.TempDir()
	in, _ := json.Marshal(map[string]string{"prompt": "yes", "session_id": "s1", "cwd": cwd})
	run := func() {
		t.Helper()
		restore := withStdin(t, string(in))
		defer restore()
		cmd := newHookUserMessageCmd()
		cmd.SetArgs(nil)
		if err := cmd.Execute(); err != nil {
			t.Fatalf("hook user-message: %v", err)
		}
	}

	run() // first submission: saved
	run() // sibling registration for the same event: skipped

	// Age the claim marker 15 seconds, about the shortest gap between two
	// turns once the agent has replied in between.
	dir := filepath.Join(root, "hook-dedup")
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("no dedup marker written (err=%v)", err)
	}
	old := time.Now().Add(-15 * time.Second)
	for _, e := range entries {
		if err := os.Chtimes(filepath.Join(dir, e.Name()), old, old); err != nil {
			t.Fatal(err)
		}
	}
	run() // the user says "yes" again: saved

	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	facts, err := st.FactsSince(time.Time{}, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Errorf("saved %d facts, want 2 (sibling skipped, later repeat kept)", len(facts))
	}
}
