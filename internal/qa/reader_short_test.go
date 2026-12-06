package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseReaderShort(t *testing.T) {
	for in, want := range map[string]bool{"": false, "1": true, "0": false} {
		if got, err := ParseReaderShort(in); err != nil || got != want {
			t.Errorf("%q = %v, %v", in, got, err)
		}
	}
	if _, err := ParseReaderShort("x"); err == nil {
		t.Error("bad value accepted")
	}
}

func TestBoilerplateMeta(t *testing.T) {
	drop := [][2]string{
		{"turn_id", "anything"}, {"Agent_ID", "a1"},
		{"ref", "0f8e2c1a-55b2-4c3e-9a77-1b2c3d4e5f60"},
		{"hash", "9f86d081884c7d659a2feaa0c55ad015"},
		{"is_subagent", "false"}, {"flag", "False"},
		{"msg", "msg_01HXa7b9C2d4E6f8G0h2"}, {"ag", "agent-a83f19c27d4e5b60"},
	}
	keep := [][2]string{
		{"cwd", "/srv/app/build-2024"}, {"git_branch", "feature/retry-cap-3"},
		{"state", "merged"}, {"url", "https://example.com/a/b/123"},
		{"labels", "bug, p1"}, {"kind", "pull_request"}, {"number", "4521"},
		{"flag", "true"}, {"title", "release_checklist_draft"},
		{"branch", "feature-profiling-2"}, {"branch", "nightlyrebuildjobs2"},
		{"score", "user_tight_s1.49"},
	}
	for _, kv := range drop {
		if !boilerplateMeta(kv[0], kv[1]) {
			t.Errorf("kept %v", kv)
		}
	}
	for _, kv := range keep {
		if boilerplateMeta(kv[0], kv[1]) {
			t.Errorf("dropped %v", kv)
		}
	}
}

func TestShortFacts(t *testing.T) {
	facts := verifyFacts()
	facts[0].Metadata = map[string]string{"session_id": "s1", "turn_idx": "2", "turn_id": "x9", "cwd": "/srv/app"}
	facts[1].Metadata = map[string]string{"state": "open"}
	out := shortFacts(facts)
	if _, ok := out[0].Metadata["turn_id"]; ok || out[0].Metadata["cwd"] != "/srv/app" || out[0].Metadata["session_id"] != "s1" || out[0].Metadata["turn_idx"] != "2" {
		t.Fatalf("metadata %v", out[0].Metadata)
	}
	if facts[0].Metadata["turn_id"] != "x9" {
		t.Fatal("input changed")
	}
	if out[0].ID != facts[0].ID || out[0].Content != facts[0].Content || !out[0].Timestamp.Equal(facts[0].Timestamp) {
		t.Fatal("fact changed beyond metadata")
	}
	// Only boilerplate provenance: kept whole, so the framing holds.
	only := verifyFacts()
	only[0].Metadata = map[string]string{"turn_id": "x9"}
	if got := shortFacts(only); got[0].Metadata["turn_id"] != "x9" {
		t.Fatal("framing-only set trimmed")
	}
	if rec := originalRecords([]types.Fact{out[1], out[0]}, facts); rec[1].Metadata["turn_id"] != "x9" || rec[0].ID != facts[1].ID {
		t.Fatal("records not mapped back")
	}
}

func TestReaderShortAsk(t *testing.T) {
	run := func(exp *Experiment) (*scriptLLM, Result) {
		facts := verifyFacts()
		facts[0].Metadata = map[string]string{"cwd": "/srv/app", "turn_id": "0f8e2c1a-55b2-4c3e-9a77-1b2c3d4e5f60", "is_subagent": "false"}
		facts[1].Metadata = map[string]string{"cwd": "/srv/app", "turn_id": "1f8e2c1a-55b2-4c3e-9a77-1b2c3d4e5f60", "is_subagent": "false"}
		p, _ := newTestPipeline(t, facts, "")
		s := &scriptLLM{MockLLM: llm.NewMockLLM(), replies: []string{"Tuesdays ⟦1⟧", "Tuesdays ⟦1⟧, for two hours ⟦2⟧"}}
		p.LLM = s
		res, err := p.Ask("when is the deploy?", 10, nil, AskOptions{Experiment: exp})
		if err != nil {
			t.Fatal(err)
		}
		return s, res
	}
	off, offRes := run(&Experiment{ReaderVerify: true})
	on, onRes := run(&Experiment{ReaderVerify: true, ReaderShort: true})
	if len(on.prompts) != 2 || !strings.Contains(off.prompts[0], "turn_id=") {
		t.Fatalf("%d calls; production prompt lacks the id", len(on.prompts))
	}
	for i, p := range on.prompts {
		if strings.Contains(p, "turn_id") || strings.Contains(p, "is_subagent") || !strings.Contains(p, "cwd=/srv/app") {
			t.Fatalf("call %d context:\n%s", i+1, contextOf(t, p))
		}
		if len(p) >= len(off.prompts[i]) {
			t.Fatalf("call %d not shorter", i+1)
		}
	}
	if len(onRes.Citations) != len(offRes.Citations) || onRes.Citations[0].FactID != offRes.Citations[0].FactID {
		t.Fatal("citations differ")
	}
}

// contextOf is the context block of a reader prompt.
func contextOf(t *testing.T, prompt string) string {
	t.Helper()
	_, rest, ok := strings.Cut(prompt, "\n\nContext:\n")
	if !ok {
		t.Fatalf("no context in\n%s", prompt)
	}
	ctx, _, _ := strings.Cut(rest, "\n\nQuestion: ")
	return ctx
}
