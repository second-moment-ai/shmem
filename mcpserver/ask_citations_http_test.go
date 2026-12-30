package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Over the hosted transport: a teammate's facts in the asker's space —
// one shared in (a replica) and one written straight into the project (a
// membership only, no replica marker) — are cited as theirs with none of
// their provenance in the prompt,
// the asker's own fact keeps its repo, and the client reads the citations
// from the structured result.
func TestAskMemoryCitationsOverHTTP(t *testing.T) {
	alice, bob, _ := accountClients(t)
	var prompt string
	testQALLMHook = func() llm.LLM { return promptLLM{llm.NewMockLLM(), &prompt} }
	t.Cleanup(func() { testQALLMHook = nil })

	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})
	call(t, bob, "set_sharing", map[string]any{"enabled": true})

	// Stamped facts arrive as sync brings them from the machine that
	// captured them, through replicate_memory: add_memory drops stamps.
	bobFact := factIDIn(t, call(t, bob, "replicate_memory", map[string]any{
		"content":  "billing retry cap is 3 after the runner storm",
		"metadata": map[string]string{types.StampRepo: "github.com/bob/private", types.StampHost: "bob-desktop", types.StampDir: "~/secret"},
	}))
	call(t, bob, "share_facts", map[string]any{"fact_ids": []string{bobFact}, "to": "alice/team"})
	call(t, bob, "replicate_memory", map[string]any{
		"content":  "billing retry jitter is 20 percent",
		"project":  "alice/team",
		"metadata": map[string]string{types.StampRepo: "github.com/bob/private"},
	})
	call(t, alice, "replicate_memory", map[string]any{
		"content":  "billing retry backoff base is 250ms",
		"project":  "team",
		"metadata": map[string]string{types.StampRepo: "github.com/acme/billing", types.StampHost: "laptop"},
	})

	res, err := alice.Ask(context.Background(), "what is the billing retry cap, backoff and jitter?", remotedb.AskOptions{Project: "team"})
	if err != nil {
		t.Fatal(err)
	}
	for _, leak := range []string{"github.com/bob/private", "bob-desktop", "~/secret"} {
		if strings.Contains(prompt, leak) {
			t.Errorf("bob's stamp %q reached alice's prompt:\n%s", leak, prompt)
		}
	}
	if !strings.Contains(prompt, "github.com/acme/billing · on laptop") {
		t.Errorf("alice's stamp line missing:\n%s", prompt)
	}
	if !res.Structured || len(res.Citations) != 3 || res.FactsConsulted == nil || *res.FactsConsulted != 3 {
		t.Fatalf("result = %+v", res)
	}
	byTitle := map[string]struct{ from, repo string }{}
	for _, c := range res.Citations {
		byTitle[c.Title] = struct{ from, repo string }{c.From, c.Repo}
	}
	if got := byTitle["billing retry cap is 3 after the runner storm"]; got.from != "bob" || got.repo != "" {
		t.Errorf("bob's citation = %+v, want from bob, no repo", got)
	}
	if got := byTitle["billing retry jitter is 20 percent"]; got.from != "bob" || got.repo != "" {
		t.Errorf("bob's direct write citation = %+v, want from bob, no repo", got)
	}
	if got := byTitle["billing retry backoff base is 250ms"]; got.from != "" || got.repo != "github.com/acme/billing" {
		t.Errorf("alice's citation = %+v", got)
	}
	if !strings.Contains(res.Text, "Sources\n") || !strings.Contains(res.Text, "from bob") {
		t.Errorf("text result lacks the Sources list:\n%s", res.Text)
	}
}

// Reading another account's project, the model sees its facts with only
// their audience metadata, as get_facts shows them to the reader; the
// citations still name whose they are.
func TestAskMemoryCrossUserFencesMetadata(t *testing.T) {
	alice, bob, _ := accountClients(t)
	var prompt string
	testQALLMHook = func() llm.LLM { return promptLLM{llm.NewMockLLM(), &prompt} }
	t.Cleanup(func() { testQALLMHook = nil })

	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	// The fact starts in a project of alice's own, then joins the one bob
	// reads.
	call(t, alice, "create_project", map[string]any{"name": "acq-secret"})
	stored := call(t, alice, "replicate_memory", map[string]any{
		"content": "billing retry cap is 3 after the runner storm",
		"project": "acq-secret",
		"metadata": map[string]string{"title": "Retry cap", "customer": "acme-secret",
			"source_file": "/home/user/notes.md", types.StampHost: "alice-laptop"},
	})

	call(t, alice, "add_membership", map[string]any{"fact_id": factIDIn(t, stored), "project": "team"})

	res, err := bob.Ask(context.Background(), "what is the billing retry cap?", remotedb.AskOptions{Project: "alice/team"})
	if err != nil {
		t.Fatal(err)
	}
	// The fact's oldest project is alice's own; bob is shown the one he
	// reads it through.
	if strings.Contains(prompt, "acq-secret") || strings.Contains(res.Text, "acq-secret") {
		t.Errorf("alice's other project reached bob:\nprompt: %s\nanswer: %s", prompt, res.Text)
	}
	if !strings.Contains(prompt, "title=Retry cap") {
		t.Errorf("alice's audience metadata should reach bob's prompt:\n%s", prompt)
	}
	for _, leak := range []string{"acme-secret", "/home/user/notes.md", "alice-laptop"} {
		if strings.Contains(prompt, leak) {
			t.Errorf("alice's private %q reached bob's prompt:\n%s", leak, prompt)
		}
	}
	if len(res.Citations) == 0 || res.Citations[0].From != "alice" || res.Citations[0].Repo != "" || res.Citations[0].Project != "alice/team" {
		t.Errorf("citations = %+v, want alice's fact cited from alice", res.Citations)
	}
}
