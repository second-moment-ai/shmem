package remotedb

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/remotes"
)

type askArgs struct {
	Question string `json:"question"`
}

func TestAskDefaultRemote(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())

	// No remote configured: not ok, so callers fall through to their
	// own no-LLM handling.
	if _, ok, err := AskDefaultRemote(context.Background(), "q", AskOptions{}); ok || err != nil {
		t.Fatalf("with no remote: ok=%v err=%v, want ok=false err=nil", ok, err)
	}

	var asked string
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, a askArgs) (*mcp.CallToolResult, any, error) {
		asked = a.Question
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: "the billing migration"}}}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()

	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	answer, ok, err := AskDefaultRemote(context.Background(), "what was I working on?", AskOptions{})
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if answer != "the billing migration" || asked != "what was I working on?" {
		t.Errorf("answer=%q asked=%q", answer, asked)
	}
}
