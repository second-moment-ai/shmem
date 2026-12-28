package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSessionDigestBatchMapping(t *testing.T) {
	b := sessionDigestBatch(SessionDigestInput{
		User:  "store the settings as JSON, not SQLite, so I can edit them by hand ",
		Steps: []string{"read config.go: settings are loaded in loadSettings", "  ", "ran go test ./config: 14 passed"},
		Reply: "moved settings to settings.json; SQLite is no longer used for them",
	})
	want := []string{
		"User said: store the settings as JSON, not SQLite, so I can edit them by hand",
		"Assistant step: read config.go: settings are loaded in loadSettings",
		"Assistant step: ran go test ./config: 14 passed",
		"Assistant replied: moved settings to settings.json; SQLite is no longer used for them",
	}
	if len(b) != len(want) {
		t.Fatalf("got %d facts, want %d: %+v", len(b), len(want), b)
	}
	for i, f := range b {
		if f.Content != want[i] {
			t.Errorf("fact %d = %q, want %q", i, f.Content, want[i])
		}
		if f.Source != "llm" {
			t.Errorf("fact %d source = %q, want llm (the agent wrote it)", i, f.Source)
		}
		if f.Metadata["capture"] != captureTool {
			t.Errorf("fact %d capture marker = %q, want %s", i, f.Metadata["capture"], captureTool)
		}
		// Project is carried by the resolved scope, not stamped per-fact, so a
		// cross-user write lands under the bare project name (matching add_memory).
		if f.Project != "" {
			t.Errorf("fact %d project = %q, want empty (scope/projectTag applies it)", i, f.Project)
		}
	}
	// A turn with no steps is the user line and the reply.
	if b := sessionDigestBatch(SessionDigestInput{User: "what's left?", Reply: "two failing tests in sync"}); len(b) != 2 {
		t.Errorf("no-step turn = %d facts, want 2: %+v", len(b), b)
	}
}

func TestSessionDigestWrites(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	out, err := SessionDigest(l, RequestScope{}, SessionDigestInput{
		User:  "why is the due date off by a day?",
		Steps: []string{"reverted the UTC timezone approach; it made things worse"},
		Reply: "the due bug was a swallowed TypeError from comparing a date to a datetime",
	}, GetCallerIdentity())
	if err != nil {
		t.Fatalf("SessionDigest: %v", err)
	}
	if out.Stored != 3 {
		t.Fatalf("stored=%d, want 3 (out=%+v)", out.Stored, out)
	}

	res, err := RecallMemory(l, RequestScope{}, "UTC timezone approach", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if !strings.Contains(res, "Assistant step: reverted the UTC timezone approach") {
		t.Errorf("recall did not surface the logged step: %s", res)
	}

	if _, err := SessionDigest(l, RequestScope{}, SessionDigestInput{User: " ", Steps: []string{""}}, GetCallerIdentity()); err == nil {
		t.Error("an empty turn should be refused, not stored as nothing")
	}
}

// TestSessionDigestHostedSurface pins what a hosted client sees: the
// instructions point at the capture tool, and the tool asks deferring
// clients to load it up front. A local stdio server has neither.
func TestSessionDigestHostedSurface(t *testing.T) {
	for _, hosted := range []bool{true, false} {
		ctx := context.Background()
		serverT, clientT := mcp.NewInMemoryTransports()
		if _, err := NewServer(newTestLLM(), "test", hosted).Connect(ctx, serverT, nil); err != nil {
			t.Fatal(err)
		}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "agent", Version: "test"}, nil).Connect(ctx, clientT, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		instr := cs.InitializeResult().Instructions
		if got := strings.Contains(instr, captureTool); got != hosted {
			t.Errorf("hosted=%v: instructions mention %s = %v: %q", hosted, captureTool, got, instr)
		}
		tools, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var capture *mcp.Tool
		for _, tool := range tools.Tools {
			if tool.Name == captureTool {
				capture = tool
			} else if tool.Meta["anthropic/alwaysLoad"] != nil {
				t.Errorf("hosted=%v: %s is marked alwaysLoad; only %s should be", hosted, tool.Name, captureTool)
			}
		}
		if !hosted {
			if capture != nil {
				t.Errorf("local server registers %s", captureTool)
			}
			continue
		}
		if capture == nil {
			t.Fatalf("hosted server does not register %s", captureTool)
		}
		// Some clients weigh only the start of a server's instructions, so
		// the ask for an entry every turn has to start inside it.
		if at := strings.Index(instr, "Record each turn"); at < 0 || at > 512 {
			t.Errorf("hosted instructions should ask for an entry each turn near the start (found at %d): %q", at, instr)
		}
		if capture.Meta["anthropic/alwaysLoad"] != true {
			t.Errorf("%s _meta = %v, want anthropic/alwaysLoad: true", captureTool, capture.Meta)
		}
	}
}

// TestSessionDigestLegacyFacts pins the path for clients that still hold the
// tool list from before the tool took a turn: a call with a list of facts is
// stored as it is, and the listed schema asks only for the turn.
func TestSessionDigestLegacyFacts(t *testing.T) {
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	l := newTestLLM()
	ctx := context.Background()
	serverT, clientT := mcp.NewInMemoryTransports()
	if _, err := NewServer(l, "test", true).Connect(ctx, serverT, nil); err != nil {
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
	for _, tool := range tools.Tools {
		if tool.Name != captureTool {
			continue
		}
		raw, _ := json.Marshal(tool.InputSchema)
		for _, want := range []string{`"user"`, `"steps"`, `"reply"`} {
			if !strings.Contains(string(raw), want) {
				t.Errorf("listed schema lacks %s: %s", want, raw)
			}
		}
		if strings.Contains(string(raw), `"facts"`) {
			t.Errorf("listed schema should not offer the legacy facts argument: %s", raw)
		}
	}

	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: captureTool, Arguments: map[string]any{
		"facts": []string{"the refund window moved from 30 days to 45 days on December 1"},
	}})
	if err != nil || res.IsError {
		t.Fatalf("legacy facts call: err=%v result=%+v", err, res)
	}
	got, err := RecallMemory(l, RequestScope{}, "refund window", 10, 0, 0, "", "", "", "")
	if err != nil || !strings.Contains(got, "refund window moved from 30 days to 45 days") {
		t.Errorf("legacy fact not stored: %q err=%v", got, err)
	}

	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: captureTool, Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Errorf("an empty call should come back as a tool error: err=%v result=%+v", err, res)
	}
}
