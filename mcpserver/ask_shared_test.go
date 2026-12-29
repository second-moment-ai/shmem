package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
)

// recordPrompts answers every question by citing the first record, and
// keeps the prompts.
func recordPrompts(t *testing.T) *[]string {
	t.Helper()
	var prompts []string
	testQALLMHook = func() llm.LLM { return firstRecordLLM{llm.NewMockLLM(), &prompts} }
	t.Cleanup(func() { testQALLMHook = nil })
	return &prompts
}

type firstRecordLLM struct {
	*llm.MockLLM
	prompts *[]string
}

func (firstRecordLLM) CanGenerate() bool { return true }
func (p firstRecordLLM) Generate(prompt string) (string, error) {
	*p.prompts = append(*p.prompts, prompt)
	return "It holds at 42 C ⟦1⟧.", nil
}

func ask(t *testing.T, conn *remotedb.RemoteMemoryDB, question string, opts remotedb.AskOptions) remotedb.AskResult {
	t.Helper()
	res, err := conn.Ask(context.Background(), question, opts)
	if err != nil {
		t.Fatalf("ask %q: %v", question, err)
	}
	return res
}

// An account's question to its server covers what teammates shared with it,
// with no project named, and nothing else of theirs.
func TestAskCoversProjectsSharedWithTheAccount(t *testing.T) {
	alice, bob, _ := accountClients(t)
	prompts := recordPrompts(t)

	// Nothing shared yet: bob's account is empty, and says so.
	if res := ask(t, bob, "what temperature does the walrus assay hold at?", remotedb.AskOptions{}); !strings.Contains(res.Text, "no memory yet") {
		t.Fatalf("empty account: %s", res.Text)
	}

	call(t, alice, "create_project", map[string]any{"name": "notebook"})
	call(t, alice, "create_group", map[string]any{"name": "lab"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/lab", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/lab"})
	call(t, alice, "share_project", map[string]any{"project": "notebook", "group": "alice/lab", "permission": "r"})
	call(t, alice, "add_memory", map[string]any{"content": "the walrus assay holds at 42 C for nine minutes", "project": "notebook",
		"metadata": map[string]string{"bench": "b-seven-private-label", "title": "walrus hold"}})
	// Alice's own notes match the question better, and there are many.
	for i := range 40 {
		call(t, alice, "add_memory", map[string]any{"content": fmt.Sprintf("walrus assay temperature hold walrus assay temperature: private draft %d", i)})
	}
	call(t, bob, "add_memory", map[string]any{"content": "bob ordered new pipette tips", "project": "supplies"})

	res := ask(t, bob, "what temperature does the walrus assay hold at?", remotedb.AskOptions{})
	prompt := (*prompts)[len(*prompts)-1]
	if !strings.Contains(prompt, "42 C for nine minutes") {
		t.Fatalf("alice's shared fact is missing from bob's answer:\n%s", prompt)
	}
	if strings.Contains(prompt, "private draft") || strings.Contains(prompt, "b-seven-private-label") {
		t.Errorf("bob's prompt holds memory or metadata alice didn't share:\n%s", prompt)
	}
	if len(res.Citations) != 1 || res.Citations[0].From != "alice" || res.Citations[0].Project != "alice/notebook" {
		t.Errorf("citations = %+v, want one from alice in alice/notebook", res.Citations)
	}

	// Naming a project of bob's own keeps to it.
	ask(t, bob, "what temperature does the walrus assay hold at?", remotedb.AskOptions{Project: "supplies"})
	if prompt = (*prompts)[len(*prompts)-1]; strings.Contains(prompt, "42 C") {
		t.Errorf("a question about supplies drew on alice's notebook:\n%s", prompt)
	}

	// Revoked access ends it at once.
	call(t, alice, "unshare_project", map[string]any{"project": "notebook", "group": "alice/lab"})
	ask(t, bob, "what temperature does the walrus assay hold at?", remotedb.AskOptions{})
	if prompt = (*prompts)[len(*prompts)-1]; strings.Contains(prompt, "42 C") {
		t.Errorf("bob still reads the notebook after it was unshared:\n%s", prompt)
	}
}

// A question from inside a project looks there first and, when it holds
// nothing on it, everywhere.
func TestAskNearProject(t *testing.T) {
	alice, _, _ := accountClients(t)
	prompts := recordPrompts(t)
	call(t, alice, "add_memory", map[string]any{"content": "the billing deploy runs at noon", "project": "billing"})
	call(t, alice, "add_memory", map[string]any{"content": "the search deploy runs at midnight", "project": "search"})

	ask(t, alice, "when does the deploy run?", remotedb.AskOptions{Near: "billing"})
	if len(*prompts) != 1 || !strings.Contains((*prompts)[0], "noon") || strings.Contains((*prompts)[0], "midnight") {
		t.Errorf("near billing: prompts = %q", *prompts)
	}
	*prompts = nil
	res := ask(t, alice, "when does the deploy run?", remotedb.AskOptions{Near: "docs"})
	if len(*prompts) == 0 || !strings.Contains((*prompts)[len(*prompts)-1], "midnight") {
		t.Errorf("near an empty project: prompts = %q", *prompts)
	}
	if !strings.Contains(res.Text, "docs") {
		t.Errorf("the answer doesn't say it looked beyond docs: %s", res.Text)
	}
}
