package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/timearg"
)

// TestTimeArgZone pins how a bare date is read: in the machine's zone
// over stdio, where the agent runs on the same machine, and as UTC on
// the hosted server, which cannot know the caller's zone.
func TestTimeArgZone(t *testing.T) {
	was := stdioTransport.Load()
	defer stdioTransport.Store(was)
	for _, c := range []struct {
		stdio bool
		zone  *time.Location
	}{{true, time.Local}, {false, time.UTC}} {
		stdioTransport.Store(c.stdio)
		got, err := parseTimeRef("2026-12-01")
		want := time.Date(2026, 12, 1, 0, 0, 0, 0, c.zone)
		if err != nil || !got.Equal(want) {
			t.Errorf("stdio=%v: parseTimeRef(2026-12-01) = %v, %v; want %v", c.stdio, got, err, want)
		}
	}
	if got, err := parseTimeRef(""); err != nil || !got.IsZero() {
		t.Errorf("parseTimeRef(\"\") = %v, %v; want the zero time", got, err)
	}
}

// TestAskMemoryNow: the schema's YYYY/MM/DD is accepted, and a value
// no format matches is an error, not the real current time (#446).
func TestAskMemoryNow(t *testing.T) {
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	l := newTestLLM()
	if _, err := AskMemory(l, RequestScope{}, "what happened?", "2026/12/01", "", ""); err != nil {
		t.Errorf("now=2026/12/01: %v", err)
	}
	_, err := AskMemory(l, RequestScope{}, "what happened?", "last tuesday", "", "")
	if err == nil || !strings.Contains(err.Error(), "now") {
		t.Errorf("now=last tuesday: err = %v, want an error naming now", err)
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

// TestResolveForwardedSince: a local caller's sharing call is relayed to
// the remote, which reads a bare date as UTC, so a date or time is pinned
// to the instant it means here first; windows and "all" pass through.
func TestResolveForwardedSince(t *testing.T) {
	was := stdioTransport.Load()
	defer stdioTransport.Store(was)
	stdioTransport.Store(true)
	wantDate := time.Date(2026, 12, 1, 0, 0, 0, 0, time.Local).UTC().Format(time.RFC3339)
	for in, want := range map[string]any{
		"2026-12-01":           wantDate,
		"2026-12-01T08:00:00Z": "2026-12-01T08:00:00Z",
		"7d":                   "7d",
		"all":                  "all",
		"":                     "",
	} {
		args := map[string]any{"since": in}
		resolveForwardedSince(args)
		if args["since"] != want {
			t.Errorf("since %q relayed as %v, want %v", in, args["since"], want)
		}
	}
	args := map[string]any{"project": "p"}
	resolveForwardedSince(args)
	if _, ok := args["since"]; ok {
		t.Errorf("a call without since gained one: %v", args)
	}
}
