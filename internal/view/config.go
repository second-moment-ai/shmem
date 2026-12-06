// Package view maintains the view index: an opt-in, incrementally
// maintained materialized view over facts.
//
// The view is a set of keyed rows. A key names what a row is about: a
// project, a person, a task family, or the scope a rule applies to
// (project:api, person:user, task:release, scope:commit-messages). Each
// row has two columns:
//
//   - summary: merged and generalized from the notes routed to the row.
//   - exceptions: an append-only list of rules, preferences and
//     decisions, kept verbatim and never folded into the summary.
//
// Each row keeps the facts it came from, so it has provenance and can be
// rebuilt. Maintenance never runs inside add: a maintainer reads facts
// past its cursor (by arrival order), batches them by session, routes
// each batch to keys and pulls out its exceptions in one small-model
// call, and appends notes for the summary. Notes are merged into the
// summary when enough are pending, and compaction rebuilds a summary
// from all its notes at once, since a chain of incremental merges
// depends on order and drifts.
package view

import (
	"os"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Environment variables.
const (
	// EnvEnable turns the view index on (1, true, on).
	EnvEnable = "SHMEM_VIEW"
	// EnvProvider and EnvModel pick the model that maintains the view.
	// Unset, the view uses the scan provider and model (which default to
	// the QA pair).
	EnvProvider = "SHMEM_VIEW_PROVIDER"
	EnvModel    = "SHMEM_VIEW_MODEL"
	// EnvDreamProvider and EnvDreamModel pick the model that rewrites
	// rows from their history in the history-aware view. Unset, it is the
	// view model.
	EnvDreamProvider = "SHMEM_VIEW_DREAM_PROVIDER"
	EnvDreamModel    = "SHMEM_VIEW_DREAM_MODEL"
)

// dreamMaxTokens is the dream model's output limit: a row of a few
// hundred words, with room for thinking.
const dreamMaxTokens = 32000

// DreamLLMFromEnv returns the model that rewrites rows, or nil to use
// the view model.
func DreamLLMFromEnv() (llm.LLM, error) {
	model := os.Getenv(EnvDreamModel)
	if model == "" {
		return nil, nil
	}
	provider := os.Getenv(EnvDreamProvider)
	if provider == "" {
		provider = os.Getenv(EnvProvider)
	}
	return llm.NewLLM(llm.ProviderConfig{
		Provider:  provider,
		Model:     model,
		BaseURL:   os.Getenv("SHMEM_OPENAI_BASE_URL"),
		MaxTokens: dreamMaxTokens,
		Role:      llm.RoleRouting,
	})
}

// Enabled reports whether SHMEM_VIEW turns the view on.
func Enabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(EnvEnable))) {
	case "1", "true", "on", "yes":
		return true
	}
	return false
}

// maxTokens is the view model's output limit. Routing replies are JSON
// for a few rows; the headroom is for models that think before replying.
const maxTokens = 32000

// LLMFromEnv returns the model that maintains the view:
// SHMEM_VIEW_PROVIDER / SHMEM_VIEW_MODEL, else the scan LLM's.
func LLMFromEnv() (llm.LLM, error) {
	provider := os.Getenv(EnvProvider)
	model := os.Getenv(EnvModel)
	if provider == "" {
		provider, _ = llm.FirstEnv(llm.ScanProviderChain...)
		if model == "" {
			model, _ = llm.ScanModel()
		}
	}
	if provider == "" {
		// Nothing set: the scan LLM auto-detects a provider from the
		// keys in the environment.
		return llm.NewScanLLMFromEnv()
	}
	return llm.NewLLM(llm.ProviderConfig{
		Provider:  provider,
		Model:     model,
		BaseURL:   os.Getenv("SHMEM_OPENAI_BASE_URL"),
		MaxTokens: maxTokens,
		Role:      llm.RoleRouting,
	})
}
