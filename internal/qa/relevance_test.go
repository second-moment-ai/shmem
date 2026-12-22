package qa

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestClassifyFactSignal(t *testing.T) {
	cases := []struct {
		name string
		fact types.Fact
		want factSignal
	}{
		{"substantive user", types.Fact{Source: types.SourceUser, Content: "I prefer keyword search over embeddings for simplicity."}, signalSubstantive},
		{"tool by source", types.Fact{Source: types.SourceTool, Content: "[Read] /etc/hosts\n127.0.0.1 localhost"}, signalToolCapture},
		{"tool by prefix", types.Fact{Source: types.SourceUser, Content: "[Bash] go test ./...\nok"}, signalToolCapture},
		{"self-answer echo (prose)", types.Fact{Source: types.SourceLLM, Content: "Based on our conversation history, your core engineering principles include..."}, signalSelfAnswer},
		{"self-answer via api/ask", types.Fact{Source: types.SourceTool, Content: "[Bash] curl .../api/ask -d '{\"question\":\"...\"}'"}, signalSelfAnswer},
		{"shmem ask invocation", types.Fact{Source: types.SourceTool, Content: "[Bash] shmem ask \"what are my principles\""}, signalSelfAnswer},
		{"boilerplate compaction", types.Fact{Source: types.SourceUser, Content: "This session is being continued from a previous conversation that ran out of context..."}, signalBoilerplate},
	}
	for _, c := range cases {
		if got := classifyFactSignal(c.fact); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestBuildDownweight(t *testing.T) {
	sub := types.Fact{Source: types.SourceUser, Content: "I chose SQLite over Postgres."}
	tool := types.Fact{Source: types.SourceTool, Content: "[Bash] ls -la"}
	echo := types.Fact{Source: types.SourceLLM, Content: "Based on our conversation history, ..."}

	// Tools demoted, echoes strongly demoted, for every question.
	dw := buildDownweight()
	if dw == nil {
		t.Fatal("downweight should be enabled by default")
	}
	if w := dw(sub); w != 1.0 {
		t.Errorf("substantive weight = %v, want 1.0", w)
	}
	if w := dw(tool); w != 0.25 {
		t.Errorf("tool weight = %v, want 0.25", w)
	}
	if w := dw(echo); w != 0.1 {
		t.Errorf("self-answer weight = %v, want 0.1", w)
	}

	// Kill switch.
	t.Setenv("SHMEM_QA_DOWNWEIGHT", "off")
	if dw := buildDownweight(); dw != nil {
		t.Error("kill switch should return nil downweighter")
	}
}
