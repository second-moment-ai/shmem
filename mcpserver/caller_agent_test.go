package mcpserver

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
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

// toolError is the error text of a failed tool call, from either the
// call's error or its error result.
func toolError(res *mcp.CallToolResult, err error) string {
	msg := fmt.Sprint(err)
	if res != nil && len(res.Content) > 0 {
		msg += fmt.Sprint(res.Content[0])
	}
	return msg
}

// storedKinds maps each stored fact's content to its shmem_kind.
func storedKinds(t *testing.T) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, f := range localFacts(t) {
		got[f.Content] = f.Metadata["shmem_kind"]
	}
	return got
}

// Reserved metadata keys are shmem's own (types/metakeys.go): add_memory
// refuses an agent's write that sets one and stores nothing, with or
// without a dedup_key, while replicate_memory (sync pushing a stored
// fact) carries them. A sync push through add_memory from a client older than
// replicate_memory still goes through (legacySyncPush), but only with a
// dedup_key: a write without one from a session with that client's name
// is refused like an agent's.
func TestAddMemoryRejectsReservedMetaKey(t *testing.T) {
	localInstall(t)
	agent := hostedSessionAs(t, "agent")
	legacy := hostedSessionAs(t, remotedb.DefaultClientName)
	refused := []string{"spoofed read", "spoofed read with a key", "spoofed read from a legacy name"}
	for _, c := range []struct {
		cs   *mcp.ClientSession
		args map[string]any
	}{
		{agent, map[string]any{"content": refused[0], "metadata": map[string]any{"shmem_kind": "read"}}},
		{agent, map[string]any{"content": refused[1], "dedup_key": "k0", "metadata": map[string]any{"shmem_kind": "read"}}},
		{legacy, map[string]any{"content": refused[2], "metadata": map[string]any{"shmem_kind": "read"}}},
	} {
		res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: c.args})
		if err == nil && !res.IsError || !strings.Contains(toolError(res, err), "reserved for shmem") {
			t.Fatalf("add_memory %v: %+v %v, want a reserved-key error", c.args, res, err)
		}
	}
	for _, c := range []struct {
		cs           *mcp.ClientSession
		tool, client string
	}{
		{agent, "replicate_memory", "agent"},
		{legacy, "add_memory", remotedb.DefaultClientName},
	} {
		content := "a read pushed by " + c.tool + " from " + c.client
		res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: map[string]any{
			"content": content, "dedup_key": "k-" + c.tool, "metadata": map[string]any{"shmem_kind": "read"},
		}})
		if err != nil || res.IsError {
			t.Fatalf("%s from %s: %v %+v", c.tool, c.client, err, res)
		}
	}
	got := storedKinds(t)
	for _, c := range refused {
		if _, ok := got[c]; ok {
			t.Errorf("refused write %q was stored", c)
		}
	}
	for _, c := range []string{"a read pushed by replicate_memory from agent", "a read pushed by add_memory from " + remotedb.DefaultClientName} {
		if got[c] != "read" {
			t.Errorf("%q: shmem_kind = %q, want read", c, got[c])
		}
	}
}

// add_memory_batch holds the same line: an agent's entry that sets a
// reserved key refuses the whole call, dedup_key or not, so nothing in it
// is stored, while replicate_memory_batch (a first upload or shmem push
// --all) carries them, as add_memory_batch does for an older client's
// sync push, whose entries carry a dedup_key; an entry without one is
// refused even from a session with that client's name.
func TestAddMemoryBatchRejectsReservedMetaKey(t *testing.T) {
	localInstall(t)
	agent := hostedSessionAs(t, "agent")
	legacy := hostedSessionAs(t, remotedb.DefaultClientName)
	refused := []string{"an ordinary note", "spoofed read", "spoofed read with a key", "a legacy name's ordinary note", "spoofed read from a legacy name"}
	for _, c := range []struct {
		cs       *mcp.ClientSession
		ordinary string
		entry    map[string]any
	}{
		{agent, refused[0], map[string]any{"content": refused[1], "metadata": map[string]any{"shmem_kind": "read"}}},
		{agent, refused[0], map[string]any{"content": refused[2], "dedup_key": "k0", "metadata": map[string]any{"shmem_kind": "read"}}},
		{legacy, refused[3], map[string]any{"content": refused[4], "metadata": map[string]any{"shmem_kind": "read"}}},
	} {
		res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory_batch", Arguments: map[string]any{
			"facts": []map[string]any{{"content": c.ordinary}, c.entry},
		}})
		if err == nil && !res.IsError {
			t.Fatalf("add_memory_batch with %v: %+v, want a reserved-key error", c.entry, res)
		}
		if msg := toolError(res, err); !strings.Contains(msg, "reserved for shmem") || !strings.Contains(msg, "facts[1]") {
			t.Errorf("error = %q, want the reserved-key error naming facts[1]", msg)
		}
	}
	for _, c := range []struct {
		cs           *mcp.ClientSession
		tool, client string
	}{
		{agent, "replicate_memory_batch", "agent"},
		{legacy, "add_memory_batch", remotedb.DefaultClientName},
	} {
		content := "a read pushed by " + c.tool + " from " + c.client
		res, err := c.cs.CallTool(context.Background(), &mcp.CallToolParams{Name: c.tool, Arguments: map[string]any{
			"facts": []map[string]any{{"content": content, "dedup_key": "k-" + c.tool, "metadata": map[string]any{"shmem_kind": "read"}}},
		}})
		if err != nil || res.IsError {
			t.Fatalf("%s from %s: %v %+v", c.tool, c.client, err, res)
		}
	}
	got := storedKinds(t)
	for _, c := range refused {
		if _, ok := got[c]; ok {
			t.Errorf("%q from a refused batch was stored", c)
		}
	}
	for _, c := range []string{"a read pushed by replicate_memory_batch from agent", "a read pushed by add_memory_batch from " + remotedb.DefaultClientName} {
		if got[c] != "read" {
			t.Errorf("%q: shmem_kind = %q, want read", c, got[c])
		}
	}
}

// Sync reaches a server only over HTTP: a local stdio server's agents
// don't see the replication tools, and its add_memory and
// add_memory_batch refuse reserved keys even from a session named as an
// older client's sync session.
func TestReplicationToolsAreHostedOnly(t *testing.T) {
	localInstall(t)
	for hosted, want := range map[bool]bool{false: false, true: true} {
		res, err := sessionAs(t, "agent", hosted).ListTools(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"replicate_memory", "replicate_memory_batch"} {
			if got := slices.ContainsFunc(res.Tools, func(tl *mcp.Tool) bool { return tl.Name == name }); got != want {
				t.Errorf("hosted=%v: %s listed = %v, want %v", hosted, name, got, want)
			}
		}
	}
	legacy := localSessionAs(t, remotedb.DefaultClientName)
	res, err := legacy.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory", Arguments: map[string]any{
		"content": "a push to a stdio server", "dedup_key": "k1", "metadata": map[string]any{"shmem_kind": "read"},
	}})
	if err == nil && !res.IsError || !strings.Contains(toolError(res, err), "reserved for shmem") {
		t.Errorf("stdio add_memory from %s: %+v %v, want a reserved-key error", remotedb.DefaultClientName, res, err)
	}
	res, err = legacy.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_memory_batch", Arguments: map[string]any{
		"facts": []map[string]any{{"content": "a batch push to a stdio server", "dedup_key": "k2", "metadata": map[string]any{"shmem_kind": "read"}}},
	}})
	if err == nil && !res.IsError || !strings.Contains(toolError(res, err), "reserved for shmem") {
		t.Errorf("stdio add_memory_batch from %s: %+v %v, want a reserved-key error", remotedb.DefaultClientName, res, err)
	}
}

// add_membership's fact payload replicates a fact its sender stores, so
// a hosted server takes the payload's reserved keys (a read's label
// among them). Nothing replicates to a local stdio server: there an agent's
// payload may not set them.
func TestAddMembershipPayloadReservedMetaKey(t *testing.T) {
	localInstall(t)
	call := func(cs *mcp.ClientSession, content string, meta map[string]any) (*mcp.CallToolResult, error) {
		return cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "add_membership", Arguments: map[string]any{
			"fact_id": string(types.NewFactID()), "project": "team",
			"fact": map[string]any{"content": content, "source": "tool", "metadata": meta},
		}})
	}
	stdio := localSession(t)
	res, err := call(stdio, "a planted read", map[string]any{"shmem_kind": "read", "shmem_read_tool": "ask_memory"})
	if err == nil && !res.IsError || !strings.Contains(toolError(res, err), "reserved for shmem") {
		t.Errorf("stdio add_membership with shmem_kind: %+v %v, want a reserved-key error", res, err)
	}
	if res, err := call(stdio, "a plain payload", map[string]any{"branch": "dev"}); err != nil || res.IsError {
		t.Errorf("stdio add_membership without reserved keys: %+v %v", res, err)
	}
	if res, err := call(hostedSessionAs(t, "agent"), "a replicated read", map[string]any{"shmem_kind": "read"}); err != nil || res.IsError {
		t.Errorf("hosted add_membership with shmem_kind: %+v %v", res, err)
	}
	got := storedKinds(t)
	if _, ok := got["a planted read"]; ok {
		t.Error("the refused payload was stored")
	}
	if _, ok := got["a plain payload"]; !ok {
		t.Error("the plain payload was not stored")
	}
	if got["a replicated read"] != "read" {
		t.Errorf("hosted payload stored with shmem_kind %q, want read kept", got["a replicated read"])
	}
}
