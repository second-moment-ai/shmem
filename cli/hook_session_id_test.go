package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A captured memory carries the agent's session id, so a session's
// memories can be grouped and counted exactly; a hook that sends none
// leaves the key off rather than writing an empty one.
func TestSaveToMemory_StampsSessionID(t *testing.T) {
	store := filepath.Join(t.TempDir(), "store")
	t.Setenv("SHMEM_TREE_PATH", store)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_INCOGNITO", "")

	if err := saveToMemory("a prompt from a session with an id", types.SourceUser, t.TempDir(), "claude-code", "sess-123"); err != nil {
		t.Fatalf("save with session id: %v", err)
	}
	if err := saveToMemory("a prompt from an agent that sends no id", types.SourceUser, t.TempDir(), "claude-code", ""); err != nil {
		t.Fatalf("save without session id: %v", err)
	}

	memDB, err := db.Open(store, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2", len(facts))
	}
	for _, f := range facts {
		sid, has := f.Metadata["session_id"]
		switch f.Content {
		case "a prompt from a session with an id":
			if sid != "sess-123" {
				t.Errorf("session_id = %q, want sess-123", sid)
			}
		default:
			if has {
				t.Errorf("no session id was sent, but session_id = %q", sid)
			}
		}
	}
}

// A hook payload's subagent id and transcript path become fact metadata,
// the path home-relative; a payload with neither adds nothing.
func TestSessionFields(t *testing.T) {
	home, err := os.UserHomeDir()
	if err != nil {
		t.Skip("no home directory")
	}
	in := `{"session_id":"s","agent_id":"agent-7","transcript_path":"` +
		filepath.Join(home, ".claude", "projects", "p", "s.jsonl") + `"}`
	got := sessionFields([]byte(in), map[string]string{"origin": "agent"})
	want := map[string]string{
		"origin":                 "agent",
		types.MetaSubagentID:     "agent-7",
		types.MetaTranscriptPath: "~/.claude/projects/p/s.jsonl",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("sessionFields = %v, want %v", got, want)
	}
	if got := sessionFields([]byte(`{"session_id":"s"}`), nil); got != nil {
		t.Errorf("sessionFields with no session fields = %v, want nil", got)
	}
	if got := sessionFields([]byte(`not json`), nil); got != nil {
		t.Errorf("sessionFields on bad JSON = %v, want nil", got)
	}
}
