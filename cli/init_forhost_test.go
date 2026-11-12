package cli

import (
	"testing"
)

// normalizeHost maps user-supplied --for values onto canonical host
// names. Both the full forms (the canonical surface) and the short
// aliases (what users naturally type) must round-trip to the right
// canonical name; anything else is an error.
func TestNormalizeHost(t *testing.T) {
	cases := []struct {
		in   string
		want string
		err  bool
	}{
		{"", "claude-code", false},
		{"claude-code", "claude-code", false},
		{"claude", "claude-code", false},
		{"CLAUDE-CODE", "claude-code", false},
		{"  claude  ", "claude-code", false},
		{"codex-cli", "codex-cli", false},
		{"codex", "codex-cli", false},
		{"gemini-cli", "gemini-cli", false},
		{"gemini", "gemini-cli", false},
		{"openai-codex", "", true},
		{"bard", "", true},
	}
	for _, c := range cases {
		got, err := normalizeHost(c.in)
		if c.err {
			if err == nil {
				t.Errorf("normalizeHost(%q) = %q, want error", c.in, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("normalizeHost(%q) errored: %v", c.in, err)
			continue
		}
		if got != c.want {
			t.Errorf("normalizeHost(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
