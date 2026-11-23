package cli

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Turns the harness injects as user-role messages are not the user's words:
// another agent's message is kept as llm with origin=agent, a notification
// or scheduled run is dropped, and a real prompt that merely mentions a tag
// stays user.
func TestHookUserMessage_InjectedTurns(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "facts")
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_DB_PATH", dbPath)
	t.Setenv("SHMEM_TREE_PATH", "")
	t.Setenv(hookDedupDisableEnv, "off")
	recordSpawns(t)

	cwd := t.TempDir()
	prompts := []string{
		`<agent-message from="worker-1">Done: tests pass on the branch.</agent-message>`,
		"Another Claude session sent a message:\n<cross-session-message from=\"local_1\" from-name=\"fork\">\nClassifier fix landed.\n</cross-session-message>",
		"<task-notification>\n<task-id>abc</task-id>\n<status>completed</status>\n</task-notification>",
		`<task-notification id="abc">completed</task-notification>`,
		"<side-sessions-event>fork finished</side-sessions-event>",
		`<ci-monitor-event pr="12">checks green</ci-monitor-event>`,
		`<scheduled-task name="daily">run the report</scheduled-task>`,
		`[Cross-session idle notice] "are you done?"`,
		"why does <agent-message> end up as a user fact?",
		// A typed prompt delivered after a notification is kept.
		"<task-notification>\n<status>completed</status>\n</task-notification>\nplease ship the branch now",
		// An agent message behind a system reminder is still an agent's.
		"<system-reminder>be brief</system-reminder>\n<agent-message from=\"w2\">Lint is clean.</agent-message>",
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
	type saved struct {
		source types.Source
		origin string
	}
	got := map[string]saved{}
	for _, f := range facts {
		got[f.Content] = saved{f.Source, f.Metadata["origin"]}
	}
	want := map[string]saved{
		prompts[0]:                   {types.SourceLLM, "agent"},
		prompts[1]:                   {types.SourceLLM, "agent"},
		prompts[8]:                   {types.SourceUser, ""},
		"please ship the branch now": {types.SourceUser, ""},
		`<agent-message from="w2">Lint is clean.</agent-message>`: {types.SourceLLM, "agent"},
	}
	if len(got) != len(want) {
		t.Errorf("saved %d facts, want %d: %v", len(got), len(want), got)
	}
	for content, w := range want {
		g, ok := got[content]
		if !ok {
			t.Errorf("not saved: %q", content)
			continue
		}
		if g != w {
			t.Errorf("%q saved as %+v, want %+v", content, g, w)
		}
	}
}

func TestStripXMLBlocks_Attributes(t *testing.T) {
	cases := []struct{ in, want string }{
		{"keep <system-reminder>x</system-reminder> this", "keep  this"},
		{`keep <system-reminder kind="a">x</system-reminder> this`, "keep  this"},
		{"keep <system-reminder\nkind=\"a\">x</system-reminder>", "keep"},
		{"<system-reminder>a</system-reminder>mid<system-reminder x=\"1\">b</system-reminder>", "mid"},
		// A longer tag name is a different tag.
		{"<system-reminders>x</system-reminders>", "<system-reminders>x</system-reminders>"},
		// Unclosed: left alone.
		{"<system-reminder>x", "<system-reminder>x"},
	}
	for _, c := range cases {
		if got := stripXMLBlocks(c.in, "system-reminder"); got != c.want {
			t.Errorf("stripXMLBlocks(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
