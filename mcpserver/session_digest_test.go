package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestSessionDigestBatchMapping(t *testing.T) {
	b := sessionDigestBatch(SessionDigestInput{
		Facts: []string{
			"chose JSON storage over SQLite for human-editability",
			"user is on US/Pacific",
		},
	})
	if len(b) != 2 {
		t.Fatalf("got %d facts, want 2", len(b))
	}
	if b[0].Source != "llm" {
		t.Errorf("source = %q, want llm (agent-distilled)", b[0].Source)
	}
	if b[0].Metadata["capture"] != "session_digest" {
		t.Errorf("capture marker = %q, want session_digest", b[0].Metadata["capture"])
	}
	// Project is carried by the resolved scope, not stamped per-fact, so a
	// cross-user write lands under the bare project name (matching add_memory).
	if b[0].Project != "" {
		t.Errorf("project = %q, want empty (scope/projectTag applies it)", b[0].Project)
	}
}

func TestSessionDigestWrites(t *testing.T) {
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	out, err := SessionDigest(l, RequestScope{}, SessionDigestInput{
		Facts: []string{
			"the due bug was a swallowed TypeError from comparing a date to a datetime",
			"reverted the UTC timezone approach; it made things worse",
		},
	}, GetCallerIdentity())
	if err != nil {
		t.Fatalf("SessionDigest: %v", err)
	}
	if out.Stored != 2 {
		t.Fatalf("stored=%d, want 2 (out=%+v)", out.Stored, out)
	}

	res, err := RecallMemory(l, RequestScope{}, "UTC timezone approach", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if !strings.Contains(res, "made things worse") {
		t.Errorf("recall did not surface the digested fact: %s", res)
	}
}

// TestSessionDigestHostedSurface pins what a hosted client sees: the
// instructions point at session_digest, and session_digest asks deferring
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
		if got := strings.Contains(instr, "session_digest"); got != hosted {
			t.Errorf("hosted=%v: instructions mention session_digest = %v: %q", hosted, got, instr)
		}
		tools, err := cs.ListTools(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		var digest *mcp.Tool
		for _, tool := range tools.Tools {
			if tool.Name == "session_digest" {
				digest = tool
			} else if tool.Meta["anthropic/alwaysLoad"] != nil {
				t.Errorf("hosted=%v: %s is marked alwaysLoad; only session_digest should be", hosted, tool.Name)
			}
		}
		if !hosted {
			if digest != nil {
				t.Error("local server registers session_digest")
			}
			continue
		}
		if digest == nil {
			t.Fatal("hosted server does not register session_digest")
		}
		if digest.Meta["anthropic/alwaysLoad"] != true {
			t.Errorf("session_digest _meta = %v, want anthropic/alwaysLoad: true", digest.Meta)
		}
	}
}
