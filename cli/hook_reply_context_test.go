package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A short prompt is saved with the end of the reply it answers, so "use B"
// later reads (and is found) as the choice it was. Context is attached only
// when that reply is the session's newest captured turn in the same
// project, and only after the project's current .shmemignore rules.
func TestHookUserMessage_ShortPromptCarriesReplyContext(t *testing.T) {
	root := t.TempDir()
	dbPath := filepath.Join(t.TempDir(), "facts")
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	projectDir := func(name string) string {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name)
		if err := os.MkdirAll(filepath.Join(dir, ".shmem"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, ".shmem", "project"), []byte(name), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	repoA, repoB := projectDir("alpha"), projectDir("beta")

	run := func(newCmd func() *cobra.Command, payload map[string]string) {
		t.Helper()
		in, _ := json.Marshal(payload)
		restore := withStdin(t, string(in))
		defer restore()
		c := newCmd()
		c.SetArgs(nil)
		if err := c.Execute(); err != nil {
			t.Fatalf("hook: %v", err)
		}
	}
	reply := func(session, cwd, text string) {
		run(newHookResponseCmd, map[string]string{"last_assistant_message": text, "session_id": session, "cwd": cwd})
	}
	prompt := func(session, cwd, text string) {
		run(newHookUserMessageCmd, map[string]string{"prompt": text, "session_id": session, "cwd": cwd})
	}

	// Answers the reply before it: context attached.
	reply("s1", repoA, "Option A keeps the one-minute dedup window.\n\nOption B narrows it to ten seconds. Which do you want?")
	prompt("s1", repoA, "use B")
	// A long prompt stands on its own.
	long := "please write the migration plan for the staging hosts first"
	prompt("s1", repoA, long)
	// The reply to the long prompt was never captured, so the newest turn
	// is a user prompt: no context, rather than the older reply's.
	prompt("s1", repoA, "thanks")
	// No reply in this session at all.
	prompt("s2", repoA, "yes")
	// A reply captured in repo A is not carried into repo B.
	reply("s3", repoA, "Deploy alpha with the internal hostname alpha-db-7 now?")
	prompt("s3", repoB, "go ahead")
	// A redact rule added after the reply was captured still applies.
	reply("s4", repoA, "The staging password is hunter2-stage. Rotate it now?")
	if err := os.WriteFile(filepath.Join(root, ".shmemignore"), []byte("hunter2-[a-z]+\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prompt("s4", repoA, "rotate it")
	// Another agent's message is stored as llm but is not the assistant's
	// reply: the short prompt after it is saved alone.
	prompt("s5", repoA, `<agent-message from="w1">Shall I merge the branch?</agent-message>`)
	prompt("s5", repoA, "sure")

	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	facts, err := st.FactsSince(time.Time{}, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	saved := map[string]string{}
	for _, f := range facts {
		if f.Source == types.SourceUser {
			saved[strings.SplitN(f.Content, "\n", 2)[0]] = f.Content
		}
	}

	for start, want := range map[string]string{
		"use B":     "use B\n\n[replying to the assistant: Option A keeps the one-minute dedup window. Option B narrows it to ten seconds. Which do you want?]",
		long:        long,
		"thanks":    "thanks",
		"yes":       "yes",
		"go ahead":  "go ahead",
		"rotate it": "rotate it\n\n[replying to the assistant: The staging password is . Rotate it now?]",
		"sure":      "sure",
	} {
		if got := saved[start]; got != want {
			t.Errorf("prompt %q saved as %q, want %q", start, got, want)
		}
	}
}

func TestTailExcerpt(t *testing.T) {
	cases := []struct {
		in   string
		n    int
		want string
	}{
		{"short  reply\n\nhere", 40, "short reply here"},
		{"one two three four", 10, "…three four"},
		{"abcdefghijkl", 5, "…hijkl"},
		{"", 10, ""},
	}
	for _, c := range cases {
		if got := tailExcerpt(c.in, c.n); got != c.want {
			t.Errorf("tailExcerpt(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}
