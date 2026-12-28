package cli

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/caller"
)

// Only a person at a terminal is asked. An agent is never asked, even
// when its shell runs commands in a pseudo-terminal.
func TestOfferTelemetryOnlyToAPersonAtATerminal(t *testing.T) {
	for _, tc := range []struct {
		agent            string
		stdinTTY, outTTY bool
		want             bool
	}{
		{caller.CLI, true, true, true},
		{caller.CLI, false, true, false},
		{caller.CLI, true, false, false},
		{caller.ClaudeCode, true, true, false},
		{caller.Codex, true, true, false},
		{caller.Antigravity, true, true, false},
		{caller.Copilot, true, true, false},
		{"cursor", true, true, false},
	} {
		if got := offerTelemetryTo(tc.agent, tc.stdinTTY, tc.outTTY); got != tc.want {
			t.Errorf("offerTelemetryTo(%q, %v, %v) = %v, want %v", tc.agent, tc.stdinTTY, tc.outTTY, got, tc.want)
		}
	}
}
