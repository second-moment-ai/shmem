package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/timearg"
)

// TestTimeArgUTC: a date without an offset is UTC on every server,
// local or hosted, so the same value means the same instant everywhere.
func TestTimeArgUTC(t *testing.T) {
	was := stdioTransport.Load()
	defer stdioTransport.Store(was)
	want := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, stdio := range []bool{true, false} {
		stdioTransport.Store(stdio)
		if got, err := parseTimeRef("2026-12-01"); err != nil || !got.Equal(want) {
			t.Errorf("stdio=%v: parseTimeRef(2026-12-01) = %v, %v; want %v", stdio, got, err, want)
		}
	}
	if got, err := parseTimeRef(""); err != nil || !got.IsZero() {
		t.Errorf("parseTimeRef(\"\") = %v, %v; want the zero time", got, err)
	}
}

// TestAskMemoryNow: the schema's YYYY/MM/DD reaches the answer as the
// question's date, and a value no format matches is an error, not the
// real current time (#446).
func TestAskMemoryNow(t *testing.T) {
	localInstall(t)
	isolateProjectEnv(t)
	var prompt string
	testQALLMHook = func() llm.LLM { return promptLLM{llm.NewMockLLM(), &prompt} }
	t.Cleanup(func() { testQALLMHook = nil })
	cs := localSession(t)

	callText(t, cs, "add_memory", map[string]any{"content": "The burst clamp broke because the limiter reset on deploy.", "source": "user"})
	callText(t, cs, "ask_memory", map[string]any{"question": "what broke the burst clamp?", "now": "2026/12/01"})
	if !strings.Contains(prompt, "2026/12/01") {
		t.Errorf("now=2026/12/01 did not reach the prompt as today's date:\n%s", prompt)
	}

	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_memory", Arguments: map[string]any{"question": "what broke?", "now": "last tuesday"}})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || !strings.Contains(res.Content[0].(*mcp.TextContent).Text, "now") {
		t.Errorf("now=last tuesday: want a tool error naming now, got %+v", res.Content)
	}
}

// TestTimeArgSchemas: every time argument an agent sees describes the
// shared formats, so one learned on one tool works on all of them. The
// sync cursors are RFC3339 only and must say so.
func TestTimeArgSchemas(t *testing.T) {
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := NewServer(newTestLLM(), "test", false).Connect(ctx, serverT, nil); err != nil {
		t.Fatal(err)
	}
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(ctx, clientT, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	for _, hosted := range []bool{true, false} {
		if got := serverInstructions(hosted); !strings.Contains(got, instructionsTime) {
			t.Errorf("hosted=%v: server instructions do not say time arguments are UTC: %q", hosted, got)
		}
	}
	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cursors := map[string]bool{"list_facts_since": true, "list_memberships_since": true}
	seen := map[string]bool{}
	for _, tool := range tools.Tools {
		raw, err := json.Marshal(tool.InputSchema)
		if err != nil {
			t.Fatal(err)
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		for _, arg := range []string{"since", "before", "now"} {
			prop, ok := schema.Properties[arg]
			if !ok {
				continue
			}
			seen[tool.Name] = true
			// Sharing tools describe their arguments in the tool's
			// description rather than the schema.
			desc := prop.Description + " " + tool.Description
			if cursors[tool.Name] {
				if !strings.Contains(desc, "RFC3339 only") {
					t.Errorf("%s.%s: a sync cursor should say it is RFC3339 only: %q", tool.Name, arg, prop.Description)
				}
				continue
			}
			if !strings.Contains(desc, timearg.Formats) || !strings.Contains(desc, timearg.ZoneNote) {
				t.Errorf("%s.%s does not carry the shared time wording: %q", tool.Name, arg, prop.Description)
			}
		}
	}
	for _, name := range []string{"recall_memory", "ask_memory", "distill_facts", "share_log", "scan_shares", "list_facts_since"} {
		if !seen[name] {
			t.Errorf("%s: no time argument found; was it renamed?", name)
		}
	}
}

// TestSharingTimeArgErrors: the sharing tools' since is an error when no
// format matches, not a silent default (#446). distill_facts fell back
// to 4h before.
func TestSharingTimeArgErrors(t *testing.T) {
	alice, _, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	for _, tool := range []string{"distill_facts", "share_log", "scan_shares"} {
		_, err := alice.CallTool(context.Background(), tool, map[string]any{"since": "last tuesday"})
		if err == nil || !strings.Contains(err.Error(), "last tuesday") {
			t.Errorf("%s since=last tuesday: err = %v, want an error naming the value", tool, err)
		}
	}
}
