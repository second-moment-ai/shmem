package mcpserver

import (
	"context"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
)

// A fact written in one project and shared into another belongs to
// both. A recall scoped to the target finds it, for the owner and for
// a teammate reading through a grant, and a fact never shared stays out.
// The CLI has always scoped by membership; the server compared only the
// primary (oldest) project, so these went missing.
func TestRecallFindsFactSharedInFromAnotherProject(t *testing.T) {
	alice, bob, _ := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_project", map[string]any{"name": "notes"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})

	shared := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag", "project": "notes"}))
	call(t, alice, "add_memory", map[string]any{"content": "the deploy freeze is private to my notes", "project": "notes"})
	call(t, alice, "share_facts", map[string]any{"fact_ids": []string{shared}, "to": "team"})

	for _, c := range []struct {
		who, project string
	}{{"alice", "team"}, {"bob", "alice/team"}} {
		conn := alice
		if c.who == "bob" {
			conn = bob
		}
		got := call(t, conn, "recall_memory", map[string]any{"query": "deploy release tag freeze", "project": c.project})
		if !strings.Contains(got, "release tag") {
			t.Errorf("%s's recall in %s misses the shared fact:\n%s", c.who, c.project, got)
		}
		if strings.Contains(got, "deploy freeze") {
			t.Errorf("%s's recall in %s includes a fact never shared there:\n%s", c.who, c.project, got)
		}
	}
}

// ask_memory scopes like recall_memory: the model reads a fact shared
// into the project from another one, and never a fact left out.
func TestAskFindsFactSharedInFromAnotherProject(t *testing.T) {
	alice, bob, _ := accountClients(t)
	var prompt string
	testQALLMHook = func() llm.LLM { return promptLLM{llm.NewMockLLM(), &prompt} }
	t.Cleanup(func() { testQALLMHook = nil })

	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_project", map[string]any{"name": "notes"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	shared := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "billing retry cap is 3 after the runner storm", "project": "notes"}))
	call(t, alice, "add_memory", map[string]any{"content": "billing retry notes are private to me", "project": "notes"})
	call(t, alice, "share_facts", map[string]any{"fact_ids": []string{shared}, "to": "team"})

	for _, c := range []struct{ who, project string }{{"alice", "team"}, {"bob", "alice/team"}} {
		conn := alice
		if c.who == "bob" {
			conn = bob
		}
		prompt = ""
		if _, err := conn.Ask(context.Background(), "what is the billing retry cap?", remotedb.AskOptions{Project: c.project}); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(prompt, "retry cap is 3") {
			t.Errorf("%s's ask in %s didn't give the model the shared fact:\n%s", c.who, c.project, prompt)
		}
		if strings.Contains(prompt, "private to me") {
			t.Errorf("%s's ask in %s gave the model a fact never shared there:\n%s", c.who, c.project, prompt)
		}
	}
}
