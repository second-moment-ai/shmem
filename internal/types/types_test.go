package types

import (
	"testing"
)

func TestNewFact(t *testing.T) {
	f := NewFact("hello world", SourceUser)
	if f.ID == "" {
		t.Error("expected non-empty ID")
	}
	if f.Content != "hello world" {
		t.Errorf("expected content 'hello world', got %q", f.Content)
	}
	if f.Source != SourceUser {
		t.Errorf("expected source user, got %q", f.Source)
	}
	if f.Timestamp.IsZero() {
		t.Error("expected non-zero timestamp")
	}
	if f.Metadata == nil {
		t.Error("expected non-nil metadata")
	}
}

func TestParseSource(t *testing.T) {
	tests := []struct {
		input string
		want  Source
	}{
		{"user", SourceUser},
		{"llm", SourceLLM},
		{"tool", SourceTool},
		{"unknown", SourceUnknown},
		{"invalid", SourceUser},
		{"", SourceUser},
	}
	for _, tt := range tests {
		got := ParseSource(tt.input)
		if got != tt.want {
			t.Errorf("ParseSource(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestFactTokenCount(t *testing.T) {
	f := NewFact("hello world test", SourceUser) // 16 chars -> ~4 tokens
	tc := f.TokenCount()
	if tc < 3 || tc > 6 {
		t.Errorf("expected token count 3-6, got %d", tc)
	}
}

func TestEstimateTokens(t *testing.T) {
	if EstimateTokens("") != 0 {
		t.Error("empty string should have 0 tokens")
	}
	if EstimateTokens("hi") < 1 {
		t.Error("short string should have at least 1 token")
	}
	// 350 chars -> ~100 tokens
	text := make([]byte, 350)
	for i := range text {
		text[i] = 'a'
	}
	tokens := EstimateTokens(string(text))
	if tokens < 90 || tokens > 110 {
		t.Errorf("350 chars should be ~100 tokens, got %d", tokens)
	}
}

func TestRecallResultTokenUtilization(t *testing.T) {
	r := RecallResult{TokenBudget: 100, TokensUsed: 50}
	if r.TokenUtilization() != 0.5 {
		t.Errorf("expected 0.5, got %f", r.TokenUtilization())
	}

	r2 := RecallResult{TokenBudget: 0, TokensUsed: 50}
	if r2.TokenUtilization() != 0.0 {
		t.Errorf("expected 0.0 for no budget, got %f", r2.TokenUtilization())
	}
}

func TestFactMachine(t *testing.T) {
	for _, tc := range []struct {
		f    Fact
		want string
	}{
		{Fact{CallerUser: "dan@laptop"}, "laptop"},
		{Fact{CallerUser: "dan@example.com"}, ""},
		{Fact{CallerUser: "dan"}, ""},
		{Fact{CallerUser: "dan@"}, ""},
		{Fact{CallerUser: "dan@example.com", Metadata: map[string]string{AuthorStampKey: "dan@desktop"}}, "desktop"},
		{Fact{}, ""},
	} {
		if got := tc.f.Machine(); got != tc.want {
			t.Errorf("Machine(%+v) = %q, want %q", tc.f, got, tc.want)
		}
	}
}
