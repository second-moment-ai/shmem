package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// With no SHMEM_CALLER_AGENT in its config, the server labels a write with
// the name the client gave in the MCP handshake; a configured value wins.
func TestAddMemoryCallerAgent(t *testing.T) {
	for _, c := range []struct{ env, want string }{
		{"", "agent"}, // localSession connects as client "agent"
		{"configured-agent", "configured-agent"},
	} {
		t.Run(c.want, func(t *testing.T) {
			localInstall(t)
			t.Setenv("SHMEM_CALLER_AGENT", c.env)
			cs := localSession(t)

			res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: map[string]any{"content": "labelled by " + c.want}})
			if err != nil || res.IsError {
				t.Fatalf("add_memory: %v %+v", err, res)
			}
			for _, f := range localFacts(t) {
				if f.Content == "labelled by "+c.want {
					if f.CallerAgent != c.want {
						t.Errorf("caller_agent = %q, want %q", f.CallerAgent, c.want)
					}
					return
				}
			}
			t.Fatal("fact not stored")
		})
	}
}

func TestClientNameNil(t *testing.T) {
	if got := clientName(nil); got != "" {
		t.Errorf("clientName(nil) = %q, want empty", got)
	}
}

// A write that names no source is an agent's own note: it is stored as
// the user's, marked capture=add_memory so a share scan never takes it
// for the person's request. A write that names its source (as capture
// hooks do) is not marked.
func TestAddMemoryMarksDefaultedSource(t *testing.T) {
	localInstall(t)
	cs := localSession(t)
	for _, args := range []map[string]any{
		{"content": "an agent's note"},
		{"content": "a typed prompt", "source": "user"},
	} {
		if res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: args}); err != nil || res.IsError {
			t.Fatalf("add_memory: %v %+v", err, res)
		}
	}
	got := map[string]string{}
	for _, f := range localFacts(t) {
		if f.Source == "user" {
			got[f.Content] = f.Metadata["capture"]
		}
	}
	if got["an agent's note"] != "add_memory" || got["a typed prompt"] != "" {
		t.Errorf("capture marks = %v, want only the agent's note marked add_memory", got)
	}
}

// Metadata keys under shmem_ are shmem's own: add_memory refuses an
// agent's write that sets one and stores nothing, while a replicated
// insert (sync pushing a stored fact, with its dedup_key) carries them.
func TestAddMemoryRejectsReservedMetaKey(t *testing.T) {
	localInstall(t)
	cs := localSession(t)
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: map[string]any{
		"content": "spoofed read", "metadata": map[string]any{"shmem_kind": "read"},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(fmt.Sprint(res.Content[0]), "reserved for shmem") {
		t.Fatalf("add_memory with shmem_kind: %+v, want a reserved-key error", res)
	}
	res, err = cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: map[string]any{
		"content": "a pushed read", "dedup_key": "k1", "metadata": map[string]any{"shmem_kind": "read"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("replicated add_memory: %v %+v", err, res)
	}
	got := map[string]string{}
	for _, f := range localFacts(t) {
		got[f.Content] = f.Metadata["shmem_kind"]
	}
	if _, ok := got["spoofed read"]; ok {
		t.Error("refused write was stored")
	}
	if got["a pushed read"] != "read" {
		t.Errorf("replicated write: shmem_kind = %q, want read", got["a pushed read"])
	}
}
