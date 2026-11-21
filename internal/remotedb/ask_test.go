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
	if answer.Text != "the billing migration" || answer.Structured || asked != "what was I working on?" {
		t.Errorf("answer=%+v asked=%q", answer, asked)
	}
}

// A server that returns the structured result has its answer and
// citations read from it, not parsed from the text.
func TestAskReadsStructuredCitations(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	srv := mcp.NewServer(&mcp.Implementation{Name: "stub", Version: "test"}, nil)
	mcp.AddTool(srv, &mcp.Tool{Name: "ask_memory"}, func(_ context.Context, _ *mcp.CallToolRequest, _ askArgs) (*mcp.CallToolResult, any, error) {
		return &mcp.CallToolResult{
			Content: []mcp.Content{&mcp.TextContent{Text: "[default, 1 facts]\n\nCapped at 3 [1].\n\nSources\n  [1] retry cap"}},
			StructuredContent: map[string]any{
				"answer":          "Capped at 3 [1].",
				"question_type":   "default",
				"facts_consulted": 5,
				"citations":       []map[string]any{{"n": 1, "fact_id": "f1", "title": "retry cap", "created": "2026-09-02T14:10:00Z", "from": "priya"}},
			},
		}, nil, nil
	})
	ts := httptest.NewServer(mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv }, nil))
	defer ts.Close()
	if err := remotes.Add("origin", ts.URL, "tok"); err != nil {
		t.Fatal(err)
	}
	if err := remotes.SetDefault("origin"); err != nil {
		t.Fatal(err)
	}

	got, ok, err := AskDefaultRemote(context.Background(), "q", AskOptions{})
	if !ok || err != nil {
		t.Fatalf("ok=%v err=%v", ok, err)
	}
	if !got.Structured || got.Answer != "Capped at 3 [1]." || len(got.Citations) != 1 ||
		got.QuestionType != "default" || got.FactsConsulted == nil || *got.FactsConsulted != 5 {
		t.Fatalf("result = %+v", got)
	}
	c := got.Citations[0]
	if c.N != 1 || c.FactID != "f1" || c.From != "priya" || c.Created.IsZero() {
		t.Errorf("citation = %+v", c)
	}
}
