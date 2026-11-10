package benchmarks

import (
	"os"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

func TestOpenAISmoke(t *testing.T) {
	if os.Getenv("OPENAI_API_KEY") == "" {
		t.Skip("OPENAI_API_KEY not set")
	}

	l, err := llm.NewOpenAILLM("gpt-4.1-mini", "", "", 2048)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	resp, err := l.Generate("What is 2+2? Answer with just the number.")
	if err != nil {
		t.Fatalf("generate error: %v", err)
	}
	t.Logf("response: %q", resp)
}

func TestTogetherSmoke(t *testing.T) {
	key := os.Getenv("TOGETHER_API_KEY")
	if key == "" {
		t.Skip("TOGETHER_API_KEY not set")
	}

	l, err := llm.NewOpenAILLM(
		"meta-llama/Llama-4-Maverick-17B-128E-Instruct-FP8",
		"https://api.together.xyz/v1",
		key,
		2048,
	)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	resp, err := l.Generate("What is 2+2? Answer with just the number.")
	if err != nil {
		t.Fatalf("generate error: %v", err)
	}
	t.Logf("response: %q", resp)
}

func TestGeminiSmoke(t *testing.T) {
	if os.Getenv("GEMINI_API_KEY") == "" {
		t.Skip("GEMINI_API_KEY not set")
	}

	l, err := llm.NewGeminiLLM(llm.DefaultGeminiModel, "", 2048)
	if err != nil {
		t.Fatalf("create: %v", err)
	}

	resp, err := l.Generate("What is 2+2? Answer with just the number.")
	if err != nil {
		t.Fatalf("generate error: %v", err)
	}
	t.Logf("response: %q", resp)
}
