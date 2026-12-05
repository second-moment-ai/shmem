package benchmarks

import (
	"os"
	"testing"
)

// promptInfo says which QA prompt text produced a result. This branch has no
// prompt-file loader (SHMEM_QA_PROMPT_FILE), so every run uses the compiled
// defaults: Source and Digest are empty and Overridden is empty.
type promptInfo struct {
	Source     string   `json:"source"`
	Digest     string   `json:"digest"`
	Overridden []string `json:"overridden"`
}

// activePromptInfo describes the compiled default prompts.
func activePromptInfo() promptInfo {
	return promptInfo{Overridden: []string{}}
}

// requirePromptOverrides refuses SHMEM_QA_PROMPT_FILE, which this branch does
// not load: a run under it would measure the defaults under another name.
func requirePromptOverrides(t *testing.T) {
	t.Helper()
	if os.Getenv("SHMEM_QA_PROMPT_FILE") != "" {
		t.Fatalf("SHMEM_QA_PROMPT_FILE is set, but this branch only runs the compiled default prompts")
	}
	t.Logf("QA prompts: compiled defaults")
}
