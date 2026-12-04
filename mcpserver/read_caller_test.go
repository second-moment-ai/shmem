package mcpserver

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// An MCP read is logged under whoever made it, not under the
// caller_user / caller_agent arguments, which only filter the facts the
// read sees. Before the fix, a filtered read was logged as the filter
// value and an unfiltered one with an empty caller.
func TestMCPReadsLogTheReaderNotTheFilter(t *testing.T) {
	localInstall(t)
	isolateProjectEnv(t)
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	t.Setenv("SHMEM_CALLER_USER", "reader@host")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	cs := localSession(t) // connects as client "agent"
	ctx := context.Background()

	// A fact written by another user and agent, so the filtered reads
	// below return it and write retrievals rows. Both filter values
	// differ from the reader's, so the check catches either half of
	// the identity being taken from the filter.
	t.Setenv("SHMEM_CALLER_USER", "writer@host")
	t.Setenv("SHMEM_CALLER_AGENT", "writer-agent")
	if _, err := addMemory(newTestLLM(), "The walrus deploy runs on Tuesdays", "user"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_CALLER_USER", "reader@host")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	filter := map[string]any{"caller_user": "writer@host", "caller_agent": "writer-agent"}
	for _, call := range []struct {
		tool string
		args map[string]any
	}{
		{"recall_memory", map[string]any{"query": "walrus deploy"}},
		{"ask_memory", map[string]any{"question": "when does the walrus deploy run?"}},
	} {
		for k, v := range filter {
			call.args[k] = v
		}
		res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: call.tool, Arguments: call.args})
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", call.tool, err, res.Content[0])
		}
	}

	d, err := sql.Open("sqlite", filepath.Join(projects.GetActiveDBPath(), "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	for _, table := range []string{"activity_log", "retrievals"} {
		rows, err := d.Query(`SELECT event_type, caller_user, caller_agent FROM ` + table + ` WHERE event_type IN ('recall','ask')`)
		if err != nil {
			t.Fatal(err)
		}
		seen := map[string]bool{}
		for rows.Next() {
			var ev, cu, ca string
			if err := rows.Scan(&ev, &cu, &ca); err != nil {
				t.Fatal(err)
			}
			seen[ev] = true
			if cu != "reader@host" || ca != "agent" {
				t.Errorf("%s %s row logged (%q, %q), want the reader (reader@host, agent)", table, ev, cu, ca)
			}
		}
		rows.Close()
		if !seen["recall"] || !seen["ask"] {
			t.Errorf("%s: logged events %v, want both recall and ask", table, seen)
		}
	}
}
