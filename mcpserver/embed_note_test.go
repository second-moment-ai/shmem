package mcpserver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// brokenOllamaEmbedder configures an Ollama embedder at an address that
// refuses connections, with a model name of its own so no other test's
// cached embedder or recorded failure is reused.
func brokenOllamaEmbedder(t *testing.T, model string) {
	t.Helper()
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", model)
	t.Setenv("SHMEM_OLLAMA_URL", dead.URL)
	prev := embedNotedAt.Load()
	embedNotedAt.Store(0)
	t.Cleanup(func() { embedNotedAt.Store(prev) })
	facts := []BatchAddFact{{Content: "the deploy runbook lives in the ops wiki"}, {Content: "deploys go out on Tuesdays"}}
	if out, err := AddMemoryBatch(newTestLLM(), RequestScope{}, facts, types.CallerIdentity{}); err != nil || out.Stored != len(facts) {
		t.Fatalf("AddMemoryBatch: %+v, %v", out, err)
	}
}

func toolText(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String()
}

// An agent on a stdio session is told, once, that the embedder the user
// configured is failing: recall results otherwise look normal.
func TestRecallMemory_EmbedWarningNote(t *testing.T) {
	brokenOllamaEmbedder(t, "embed-note-stdio-test")
	cs := localSession(t)

	first := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"})
	if !strings.Contains(first, "deploy runbook") {
		t.Fatalf("recall lost its keyword results:\n%s", first)
	}
	for _, want := range []string{"(shmem note: ", "ollama/embed-note-stdio-test", llm.KeywordOnly, "SHMEM_OLLAMA_URL"} {
		if !strings.Contains(first, want) {
			t.Errorf("first recall lacks %q:\n%s", want, first)
		}
	}
	if second := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); strings.Contains(second, llm.KeywordOnly) {
		t.Errorf("the note repeated on the second recall:\n%s", second)
	}
	stats := toolText(t, cs, "get_stats", map[string]any{})
	if !strings.Contains(stats, "WARNING") || !strings.Contains(stats, llm.KeywordOnly) {
		t.Errorf("get_stats does not show the failing embedder:\n%s", stats)
	}
}

// An HTTP server's callers can't change its embedder, so their results
// carry no note; the server logs it instead.
func TestRecallMemory_NoEmbedNoteOverHTTP(t *testing.T) {
	brokenOllamaEmbedder(t, "embed-note-http-test")
	cs := hostedSessionAs(t, "agent")
	if got := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); strings.Contains(got, llm.KeywordOnly) {
		t.Errorf("a hosted server's recall carried the note:\n%s", got)
	}
}

// Off by choice is not a misconfiguration: no note.
func TestRecallMemory_NoEmbedNoteWhenOff(t *testing.T) {
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	t.Setenv("SHMEM_EMBED_MODEL", "off")
	embedNotedAt.Store(0)
	cs := localSession(t)
	if got := toolText(t, cs, "recall_memory", map[string]any{"query": "anything"}); strings.Contains(got, "(shmem note: ") {
		t.Errorf("embeddings turned off produced a note:\n%s", got)
	}
}

// ask_memory carries the note too, and the recall after it does not.
func TestAskMemory_EmbedWarningNote(t *testing.T) {
	brokenOllamaEmbedder(t, "embed-note-ask-test")
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	cs := localSession(t)
	ask := toolText(t, cs, "ask_memory", map[string]any{"question": "where is the deploy runbook?"})
	if !strings.Contains(ask, "(shmem note: ") || !strings.Contains(ask, llm.KeywordOnly) {
		t.Errorf("ask_memory lacks the note:\n%s", ask)
	}
	if got := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); strings.Contains(got, llm.KeywordOnly) {
		t.Errorf("the note repeated after ask_memory:\n%s", got)
	}
}

// A second outage, after the embedder recovered, is told again: the
// agent would otherwise read keyword-only results as normal.
func TestRecallMemory_EmbedNoteAgainAfterRecovery(t *testing.T) {
	brokenOllamaEmbedder(t, "embed-note-second-outage")
	cs := localSession(t)
	if first := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); !strings.Contains(first, llm.KeywordOnly) {
		t.Fatalf("first recall lacks the note:\n%s", first)
	}
	e := llm.EmbedderFromEnv()
	llm.RecordEmbedResult(e.ModelID(), nil) // the embedder answered once
	t.Cleanup(func() { llm.RecordEmbedResult(e.ModelID(), nil) })
	if again := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); !strings.Contains(again, llm.KeywordOnly) {
		t.Errorf("a new outage was not told:\n%s", again)
	}
	if third := toolText(t, cs, "recall_memory", map[string]any{"query": "deploy runbook"}); strings.Contains(third, llm.KeywordOnly) {
		t.Errorf("the note repeated within one outage:\n%s", third)
	}
}
