package llm

import (
	"fmt"
	"strings"
	"testing"
)

// EmbedConfig is the embedding index's resolved configuration.
type EmbedConfig struct {
	// Provider and Model name the embedder; both are empty when Off.
	Provider string
	Model    string
	// Default reports that nothing was configured and the built-in
	// default (DefaultEmbedProvider/DefaultPotionModel) applies.
	Default bool
	// Off reports that the embedding index is disabled; Reason says why.
	Off    bool
	Reason string
	// Misconfigured reports that a setting the user chose can't apply:
	// the index is off (or will fail) because of it, not by choice.
	Misconfigured bool
	// InferredFrom names where the provider came from when
	// SHMEM_EMBED_PROVIDER is unset and SHMEM_EMBED_MODEL names a
	// non-POTION model: a provider variable (SHMEM_QA_PROVIDER, ...) or
	// "the default". Empty when the provider was set or obvious.
	InferredFrom string
}

// DefaultEmbedProvider is the embedder used when SHMEM_EMBED_MODEL is
// unset: local static embeddings, in-process, with no API key.
const DefaultEmbedProvider = "potion"

// embedOffValues are the SHMEM_EMBED_MODEL (or SHMEM_EMBED_PROVIDER) values
// that turn the embedding index off.
var embedOffValues = map[string]bool{"off": true, "none": true, "disabled": true, "false": true, "0": true}

// IsEmbedOff reports whether v is one of the values that turn embeddings off.
func IsEmbedOff(v string) bool {
	return embedOffValues[strings.ToLower(strings.TrimSpace(v))]
}

// EmbedConfigFromEnv resolves the embedding configuration from the
// environment. See resolveEmbedConfig for the rules.
func EmbedConfigFromEnv() EmbedConfig {
	return resolveEmbedConfig(getenv, testing.Testing())
}

// resolveEmbedConfig applies these rules, in order:
//
//   - SHMEM_EMBED_MODEL or SHMEM_EMBED_PROVIDER set to off (or none,
//     disabled, false, 0) turns the index off.
//   - SHMEM_EMBED_MODEL set to a POTION model name, with
//     SHMEM_EMBED_PROVIDER unset, uses the potion provider.
//   - SHMEM_EMBED_MODEL set to an unknown potion-* name, with
//     SHMEM_EMBED_PROVIDER unset, is a misconfiguration (a misspelled
//     POTION model): the index is off and the caller warns.
//   - SHMEM_EMBED_MODEL set otherwise names the model; the provider comes
//     from EmbedProviderFromEnv, as it always has, so configured setups
//     keep what they have. InferredFrom records where it came from when
//     SHMEM_EMBED_PROVIDER is unset.
//   - Unset, with SHMEM_EMBED_PROVIDER naming another provider, the index
//     is off: those providers have no default model to pick. That is a
//     misconfiguration, not a choice.
//   - Unset, under `go test` the index is off, so no test loads or
//     downloads a model unless it asks for one.
//   - Unset, with SHMEM_EMBED_PROVIDER unset or potion, the default is
//     potion with DefaultPotionModel.
func resolveEmbedConfig(get func(string) string, underTest bool) EmbedConfig {
	model := strings.TrimSpace(get("SHMEM_EMBED_MODEL"))
	provider := strings.TrimSpace(get("SHMEM_EMBED_PROVIDER"))
	switch {
	case IsEmbedOff(model):
		return EmbedConfig{Off: true, Reason: "SHMEM_EMBED_MODEL=" + model}
	case IsEmbedOff(provider):
		return EmbedConfig{Off: true, Reason: "SHMEM_EMBED_PROVIDER=" + provider}
	case model != "" && provider == "" && IsPotionModel(model):
		// A POTION model name only makes sense with the potion provider;
		// falling back to the QA/LLM provider would ask Ollama or OpenAI
		// for a model they don't have.
		return EmbedConfig{Provider: DefaultEmbedProvider, Model: model}
	case model != "" && provider == "" && strings.HasPrefix(strings.ToLower(model), "potion-"):
		return EmbedConfig{Off: true, Misconfigured: true,
			Reason: fmt.Sprintf("SHMEM_EMBED_MODEL=%s is not a POTION model shmem knows (try %s)", model, DefaultPotionModel)}
	case model != "":
		cfg := EmbedConfig{Provider: embedProvider(get), Model: model}
		if provider == "" {
			cfg.InferredFrom = "the default"
			for _, key := range []string{"SHMEM_QA_PROVIDER", "SHMEM_LLM_PROVIDER"} {
				if get(key) != "" {
					cfg.InferredFrom = key
					break
				}
			}
		}
		return cfg
	case provider != "" && !strings.EqualFold(provider, DefaultEmbedProvider):
		return EmbedConfig{Off: true, Misconfigured: true,
			Reason: fmt.Sprintf("SHMEM_EMBED_PROVIDER=%s has no default model; set SHMEM_EMBED_MODEL", provider)}
	case underTest:
		return EmbedConfig{Off: true, Reason: "off under go test unless SHMEM_EMBED_MODEL is set"}
	default:
		return EmbedConfig{Provider: DefaultEmbedProvider, Model: DefaultPotionModel, Default: true}
	}
}

// IsPotionModel reports whether name is a POTION model name that
// SHMEM_EMBED_MODEL accepts.
func IsPotionModel(name string) bool {
	_, ok := potionModels[strings.ToLower(strings.TrimSpace(name))]
	return ok
}

// Label is provider/model, for status output.
func (c EmbedConfig) Label() string {
	if c.Off {
		return "off"
	}
	return c.Provider + "/" + c.Model
}
