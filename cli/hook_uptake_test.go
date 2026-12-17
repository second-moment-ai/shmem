package cli

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// The capture hook that saves the third action after a cited ask closes
// the ask's window, and settles its uptake then.
func TestHookSettlesUptake(t *testing.T) {
	dbPath := usageHookEnv(t)
	cwd := t.TempDir()

	st, err := store.Open(filepath.Join(dbPath, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	// Enough unrelated facts that the cited fact's words are rare.
	var filler []types.Fact
	for i := 0; i < 1500; i++ {
		filler = append(filler, types.Fact{ID: types.FactID(fmt.Sprintf("filler-%d", i)),
			Content: fmt.Sprintf("gardening note %d about tomatoes", i), Source: types.SourceUser,
			Timestamp: time.Now().Add(-time.Hour)})
	}
	filler = append(filler, types.Fact{ID: "cited-1", Source: types.SourceLLM, Timestamp: time.Now().Add(-time.Hour),
		Content: "The flaky retries came from the watchdog throttle; we pinned grpcurl and bumped the backoff ceiling."})
	if err := st.AddBatch(filler); err != nil {
		t.Fatal(err)
	}
	// What an MCP ask_memory left behind.
	r := &usage.Read{ID: "r_ask1", Time: time.Now(), Surface: usage.SurfaceMCP, SessionID: "spawn-id",
		ToolUseID: "toolu_ask_1", NCited: 1, Cites: []usage.Cite{{N: 1, FactID: "cited-1"}}}
	if err := st.LogReadRetrievals("ask", []string{"cited-1"}, "why are the retries flaky?", "", "", r); err != nil {
		t.Fatal(err)
	}
	if err := st.LogRead("ask", "succeeded", "", "", r); err != nil {
		t.Fatal(err)
	}
	st.Close()

	hook := func(tool, id string, input map[string]any, resp any) {
		t.Helper()
		if err := runHookCmd(t, newHookToolUseCmd(), map[string]any{
			"tool_name": tool, "tool_input": input, "tool_response": resp,
			"tool_use_id": id, "session_id": "sess", "cwd": cwd,
		}); err != nil {
			t.Fatal(err)
		}
	}
	uptakeOf := func() usage.Summary {
		t.Helper()
		s, err := usage.LoadSummary(dbPath, usage.Filter{SessionID: "sess"})
		if err != nil {
			t.Fatal(err)
		}
		return s
	}

	hook("mcp__shmem__ask_memory", "toolu_ask_1", map[string]any{"question": "why are the retries flaky?"},
		`{"answer":"The watchdog throttle caused it ⟦1⟧; grpcurl was pinned and the backoff ceiling raised.","citations":[]}`)
	hook("Bash", "toolu_n1", map[string]any{"command": "grep -rn watchdog internal/"},
		map[string]any{"stdout": "internal/net/watchdog.go: throttle = 5", "stderr": ""})
	hook("Bash", "toolu_n2", map[string]any{"command": "go test ./internal/net/"},
		map[string]any{"stdout": "ok  internal/net 0.1s", "stderr": ""})
	if s := uptakeOf(); s.AsksCited != 1 || s.AsksUptakePending != 1 {
		t.Fatalf("decided before the window closed: %+v", s)
	}
	hook("Bash", "toolu_n3", map[string]any{"command": "sed -i s/throttle = 5/throttle = 9/ internal/net/watchdog.go"},
		map[string]any{"stdout": "", "stderr": ""})
	if s := uptakeOf(); s.AsksUsed != 1 || s.AsksUptakePending != 0 {
		t.Errorf("uptake not settled by the hook: %+v", s)
	}
}
