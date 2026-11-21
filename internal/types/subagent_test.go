package types

import "testing"

func TestSpeaker(t *testing.T) {
	for _, tc := range []struct {
		f    Fact
		want Source
	}{
		{Fact{Source: SourceTool, Content: "[Agent] Find the flaky test\nThe flake is a shared temp dir."}, SourceLLM},
		{Fact{Source: SourceTool, Content: "[SubagentHandback] {\"message\":\"Done: CI is green.\"}"}, SourceLLM},
		{Fact{Source: SourceTool, Content: "[Bash] go test ./...\nok"}, SourceTool},
		{Fact{Source: SourceTool, Content: "[AgentList] {}"}, SourceTool},
		{Fact{Source: SourceUser, Content: "[Agent] is what I called it"}, SourceUser},
	} {
		if got := Speaker(tc.f); got != tc.want {
			t.Errorf("Speaker(%q) = %q, want %q", tc.f.Content, got, tc.want)
		}
	}
}
