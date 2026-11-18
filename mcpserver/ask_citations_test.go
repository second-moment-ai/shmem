package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// citingLLM answers citing record [1], plus a marker naming no record.
type citingLLM struct{ *llm.MockLLM }

func (citingLLM) CanGenerate() bool { return true }
func (citingLLM) Generate(string) (string, error) {
	return "The limiter reset on deploy [1][9].", nil
}

// ask_memory resolves the answer's markers: the text ends with a Sources
// list carrying full fact ids, and the structured result lists the
// citations so an agent can open them with get_facts.
func TestAskMemoryCitesSources(t *testing.T) {
	localInstall(t)
	isolateProjectEnv(t)
	testQALLMHook = func() llm.LLM { return citingLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	cs := localSession(t)

	callText(t, cs, "add_memory", map[string]any{"content": "The burst clamp broke because the limiter reset on deploy.", "source": "user"})
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: "ask_memory", Arguments: map[string]any{"question": "what broke the burst clamp?"}})
	if err != nil {
		t.Fatal(err)
	}
	text := res.Content[0].(*mcp.TextContent).Text
	if !strings.Contains(text, "The limiter reset on deploy [1].") {
		t.Errorf("answer markers not resolved:\n%s", text)
	}

	raw, _ := json.Marshal(res.StructuredContent)
	var out AskOutput
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("structured content %s: %v", raw, err)
	}
	if len(out.Citations) != 1 || out.Citations[0].N != 1 || out.Citations[0].FactID == "" {
		t.Fatalf("citations = %+v", out.Citations)
	}
	c := out.Citations[0]
	if !strings.Contains(text, "Sources\n  [1] The burst clamp broke because the limiter reset on deploy.") || !strings.Contains(text, c.FactID) {
		t.Errorf("Sources list missing or without the full id %s:\n%s", c.FactID, text)
	}
	if out.Answer != "The limiter reset on deploy [1]." {
		t.Errorf("structured answer = %q", out.Answer)
	}
}
