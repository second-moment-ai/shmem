package llm

import (
	"testing"

	anthropic "github.com/anthropics/anthropic-sdk-go"
)

// FirstTextBlock guards against the always-thinking-model bug: Claude
// Fable/Mythos put a "thinking" block before the "text" block, so a naive
// Content[0].Text read silently returns "" instead of the real answer.
func TestFirstTextBlock_SkipsLeadingThinkingBlock(t *testing.T) {
	content := []anthropic.ContentBlockUnion{
		{Type: "thinking", Thinking: "let me work through this..."},
		{Type: "text", Text: "the answer"},
	}
	if got := FirstTextBlock(content); got != "the answer" {
		t.Errorf("FirstTextBlock = %q, want %q", got, "the answer")
	}
}

func TestFirstTextBlock_TextOnly(t *testing.T) {
	content := []anthropic.ContentBlockUnion{
		{Type: "text", Text: "the answer"},
	}
	if got := FirstTextBlock(content); got != "the answer" {
		t.Errorf("FirstTextBlock = %q, want %q", got, "the answer")
	}
}

func TestFirstTextBlock_NoTextBlock(t *testing.T) {
	content := []anthropic.ContentBlockUnion{
		{Type: "thinking", Thinking: "just thinking, no answer emitted"},
	}
	if got := FirstTextBlock(content); got != "" {
		t.Errorf("FirstTextBlock = %q, want empty string", got)
	}
}

func TestFirstTextBlock_Empty(t *testing.T) {
	if got := FirstTextBlock(nil); got != "" {
		t.Errorf("FirstTextBlock(nil) = %q, want empty string", got)
	}
}

// Multiple text blocks (rare, but the union type allows repeats) should
// return the first one, matching the prior Content[0]-style intent for the
// common single-text-block case.
func TestFirstTextBlock_MultipleTextBlocksReturnsFirst(t *testing.T) {
	content := []anthropic.ContentBlockUnion{
		{Type: "text", Text: "first"},
		{Type: "text", Text: "second"},
	}
	if got := FirstTextBlock(content); got != "first" {
		t.Errorf("FirstTextBlock = %q, want %q", got, "first")
	}
}
