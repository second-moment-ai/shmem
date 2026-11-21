package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A short prompt is saved with the end of the reply it answers, so "use B"
// later reads (and is found) as the choice it was. Long prompts stand on
// their own, and a reply from another session is never borrowed.
func TestHookUserMessage_ShortPromptCarriesReplyContext(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "facts")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)
	cwd := t.TempDir()

	hook := func(newCmd func() interface{ Execute() error }, payload map[string]string) {
		t.Helper()
		in, _ := json.Marshal(payload)
		restore := withStdin(t, string(in))
		defer restore()
		if err := newCmd().Execute(); err != nil {
			t.Fatalf("hook: %v", err)
		}
	}
	reply := func(session, text string) {
		hook(func() interface{ Execute() error } { c := newHookResponseCmd(); c.SetArgs(nil); return c },
			map[string]string{"last_assistant_message": text, "session_id": session, "cwd": cwd})
	}
	prompt := func(session, text string) {
		hook(func() interface{ Execute() error } { c := newHookUserMessageCmd(); c.SetArgs(nil); return c },
			map[string]string{"prompt": text, "session_id": session, "cwd": cwd})
	}

	reply("s1", "Option A keeps the one-minute dedup window.\n\nOption B narrows it to ten seconds. Which do you want?")
	prompt("s1", "use B")
	long := "please write the migration plan for the staging hosts first"
	prompt("s1", long)
	prompt("s2", "yes")

	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	facts, err := st.FactsSince(time.Time{}, 100, "")
	if err != nil {
		t.Fatal(err)
	}
	byStart := map[string]string{}
	for _, f := range facts {
		if f.Source == types.SourceUser {
			byStart[strings.SplitN(f.Content, "\n", 2)[0]] = f.Content
		}
	}

	want := "use B\n\n[replying to the assistant: Option A keeps the one-minute dedup window. Option B narrows it to ten seconds. Which do you want?]"
	if got := byStart["use B"]; got != want {
		t.Errorf("short prompt saved as %q, want %q", got, want)
	}
	if got := byStart[long]; got != long {
		t.Errorf("long prompt saved as %q, want it unchanged", got)
	}
	if got := byStart["yes"]; got != "yes" {
		t.Errorf("prompt in a session with no reply saved as %q, want %q", got, "yes")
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
