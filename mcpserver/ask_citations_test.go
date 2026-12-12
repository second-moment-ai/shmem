package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// citingLLM answers citing record [1], plus a marker naming no record.
type citingLLM struct{ *llm.MockLLM }

func (citingLLM) CanGenerate() bool { return true }
func (citingLLM) Generate(string) (string, error) {
	return "The limiter reset on deploy ⟦1⟧⟦9⟧.", nil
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

// promptLLM records the prompt and cites both records.
type promptLLM struct {
	*llm.MockLLM
	prompt *string
}

func (promptLLM) CanGenerate() bool { return true }
func (p promptLLM) Generate(prompt string) (string, error) {
	*p.prompt = prompt
	return "Retries cap at 3 ⟦1⟧ with 250ms backoff ⟦2⟧ and jitter ⟦3⟧.", nil
}

// On a server the owner is set from credentials, so a teammate's fact
// written into the asker's project is cited as theirs even with no
// replica marker; a local server can't trust that field and doesn't.
func TestAskMemoryCitesTeammateOnServer(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	var prompt string
	testQALLMHook = func() llm.LLM { return promptLLM{llm.NewMockLLM(), &prompt} }
	t.Cleanup(func() { testQALLMHook = nil })
	l := newTestLLM()

	owner := RequestScope{User: "dan", Project: "team-memories"}
	if _, err := AddMemoryFull(l, owner, "billing retry backoff base is 250ms", "user",
		types.CallerIdentity{User: "dan"}, map[string]string{types.StampRepo: "github.com/acme/billing"}, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	writer := RequestScope{Owner: "dan", User: "taylor", CrossUser: true, Project: "team-memories"}
	if _, err := AddMemoryFull(l, writer, "billing retry cap is 3 after the runner storm", "user",
		types.CallerIdentity{User: "taylor"}, nil, "", "", time.Time{}); err != nil {
		t.Fatal(err)
	}

	_, out, err := askMemory(nil, l, owner, "what is the billing retry cap and backoff?", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	from := map[string]string{}
	repo := map[string]string{}
	for _, c := range out.Citations {
		from[c.Title], repo[c.Title] = c.From, c.Repo
	}
	if len(out.Citations) != 2 || from["billing retry cap is 3 after the runner storm"] != "taylor" || from["billing retry backoff base is 250ms"] != "" {
		t.Fatalf("citations = %+v", out.Citations)
	}
	if repo["billing retry backoff base is 250ms"] != "github.com/acme/billing" {
		t.Errorf("own citation lost its repo: %+v", out.Citations)
	}
	if !strings.Contains(prompt, "github.com/acme/billing") {
		t.Errorf("own stamp line missing from prompt:\n%s", prompt)
	}
}
