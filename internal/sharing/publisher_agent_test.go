package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/caller"
)

// The actor agent on share events follows the CLI's resolution, so it isn't
// blank once the global SHMEM_CALLER_AGENT default is gone.
func TestNewPublisherActorAgent(t *testing.T) {
	for _, k := range append([]string{"SHMEM_CALLER_AGENT"}, caller.DetectionEnv()...) {
		t.Setenv(k, "")
	}
	if got := NewPublisher().ActorAgent; got != "cli" {
		t.Errorf("ActorAgent from a terminal = %q, want cli", got)
	}
	t.Setenv("CLAUDECODE", "1")
	if got := NewPublisher().ActorAgent; got != "claude-code" {
		t.Errorf("ActorAgent under Claude Code = %q, want claude-code", got)
	}
}
