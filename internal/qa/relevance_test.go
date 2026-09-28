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

	// Synthesis-leaning (default): tools demoted, echoes strongly demoted.
	dw := buildDownweight(QuestionDefault)
	if dw == nil {
		t.Fatal("downweight should be enabled by default")
	}
	if w := dw(sub); w != 1.0 {
		t.Errorf("substantive weight = %v, want 1.0", w)
	}
	if w := dw(tool); w >= 1.0 {
		t.Errorf("tool weight for default = %v, want <1", w)
	}
	if w := dw(echo); w > 0.2 {
		t.Errorf("self-answer weight = %v, want strongly demoted", w)
	}

	// Temporal: tools stay neutral (recent activity may matter).
	dwT := buildDownweight(QuestionTemporal)
	if w := dwT(tool); w != 1.0 {
		t.Errorf("tool weight for temporal = %v, want 1.0 (neutral)", w)
	}
	if w := dwT(echo); w > 0.2 {
		t.Errorf("self-answer weight for temporal = %v, want demoted regardless", w)
	}

	// Kill switch.
	t.Setenv("SHMEM_QA_DOWNWEIGHT", "off")
	if dw := buildDownweight(QuestionDefault); dw != nil {
		t.Error("kill switch should return nil downweighter")
	}
}
