package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/agentnote"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// answeringLLM is a mock that can also generate, so ask_memory answers.
type answeringLLM struct{ *llm.MockLLM }

func (answeringLLM) CanGenerate() bool               { return true }
func (answeringLLM) Generate(string) (string, error) { return "The limiter reset on deploy.", nil }

func callText(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) string {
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

// The agent is asked to offer usage reporting once per machine, after
// an answer that drew on facts, and set_telemetry records the answer.
func TestAskMemoryOffersUsageReportingOnce(t *testing.T) {
	localInstall(t)
	isolateProjectEnv(t)
	t.Setenv("SHMEM_TELEMETRY", "")
	for _, k := range telemetry.CIEnvVars {
		t.Setenv(k, "")
	}
	telemetry.Invalidate()
	t.Cleanup(telemetry.Invalidate)
	testQALLMHook = func() llm.LLM { return answeringLLM{llm.NewMockLLM()} }
	t.Cleanup(func() { testQALLMHook = nil })
	cs := localSession(t)

	callText(t, cs, "add_memory", map[string]any{"content": "The burst clamp broke because the limiter reset on deploy.", "source": "user"})
	first := callText(t, cs, "ask_memory", map[string]any{"question": "what broke the burst clamp?"})
	if !strings.Contains(first, agentnote.TelemetryOffer) {
		t.Fatalf("first answer has no usage-reporting note:\n%s", first)
	}
	second := callText(t, cs, "ask_memory", map[string]any{"question": "what broke the burst clamp?"})
	if strings.Contains(second, agentnote.TelemetryOffer) {
		t.Fatalf("second answer repeats the note:\n%s", second)
	}

	callText(t, cs, "set_telemetry", map[string]any{"enabled": false})
	data, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), ".shmem", "telemetry"))
	if err != nil || strings.TrimSpace(string(data)) != "declined" {
		t.Fatalf("telemetry setting = %q (%v), want declined", data, err)
	}
	if telemetry.Enabled() {
		t.Fatal("usage reporting on after the user declined")
	}
}
