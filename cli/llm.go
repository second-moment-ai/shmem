package cli

import (
	"fmt"
	"os"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// getLLM creates an LLM based on env vars and global flags. Used by commands
// that need a routing/synthesis LLM.
func getLLM() llm.LLM {
	applyLLMFlags()
	l, err := llm.NewLLMFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: LLM unavailable (%v), using MockLLM\n", err)
		return llm.NewMockLLM()
	}
	return l
}

// applyLLMFlags puts --model and --ollama-url into the environment, where
// the LLM and embedder constructors read them.
func applyLLMFlags() {
	if globalFlags.Model != "" {
		os.Setenv("SHMEM_LLM_MODEL", globalFlags.Model)
	}
	if globalFlags.OllamaURL != "" {
		os.Setenv("SHMEM_OLLAMA_URL", globalFlags.OllamaURL)
	}
}
