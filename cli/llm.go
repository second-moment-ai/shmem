package cli

import (
	"fmt"
	"os"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qasetup"
)

// getLLM creates an LLM based on env vars and global flags. Used by commands
// that need a routing/synthesis LLM (`shmem ask`, `shmem query`, etc.).
func getLLM() llm.LLM {
	if globalFlags.Model != "" {
		os.Setenv("SHMEM_LLM_MODEL", globalFlags.Model)
	}
	if globalFlags.OllamaURL != "" {
		os.Setenv("SHMEM_OLLAMA_URL", globalFlags.OllamaURL)
	}

	// Nothing here calls a model when the account answers, so there is no
	// provider to look for, or to warn about.
	if globalFlags.Model == "" && qasetup.Who() == qasetup.Account {
		return llm.NewMockLLM()
	}
	l, err := llm.NewLLMFromEnv()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: LLM unavailable (%v), using MockLLM\n", err)
		return llm.NewMockLLM()
	}
	return l
}
