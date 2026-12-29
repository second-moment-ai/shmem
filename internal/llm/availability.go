package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
)

// ErrNoQAProvider means nothing can synthesize an answer: no provider is
// configured, no API key is in the environment, and no local Ollama is
// serving. Callers wrap it with NoQAProviderHelp so the user learns how to
// fix it rather than seeing a connection-refused from a fallback guess.
var ErrNoQAProvider = errors.New("no LLM configured to answer questions")

// NoQAProviderHelp is the note shown wherever shmem can't answer for lack
// of an LLM: by `shmem install` when it finds none, and by `ask` (CLI and
// MCP) when one is needed. One text, so the install-time warning and the
// ask-time failure tell the user the same thing.
func NoQAProviderHelp(envFile string) string {
	return fmt.Sprintf(`shmem needs an LLM to answer questions, and found none on this machine.
Memories are saved either way; answers start working once you have one:

  - a shmem account: sign in with `+"`shmem login`"+` and it answers for you,
    with no key of your own
  - or an API key: add ANTHROPIC_API_KEY=... (or OPENAI_API_KEY,
    GEMINI_API_KEY, OPENROUTER_API_KEY) to %s
  - or sign in to Claude Code or Codex, and shmem will answer through it
  - or, to keep everything on this machine, a local model: install Ollama
    and run `+"`ollama pull %s`"+`. On most laptops its answers are slow
    and noticeably worse than the options above.

shmem picks it up the next time you ask.`, envFile, DefaultOllamaModel)
}

// NoQAProviderError is ErrNoQAProvider carrying the setup note as its
// message, for surfaces that show an error verbatim (CLI exit, MCP tool
// error) — the note already says what's wrong, so it isn't prefixed again.
func NoQAProviderError(envFile string) error {
	return noQAProviderError{help: NoQAProviderHelp(envFile)}
}

type noQAProviderError struct{ help string }

func (e noQAProviderError) Error() string { return e.help }
func (e noQAProviderError) Unwrap() error { return ErrNoQAProvider }

// QAProviderAvailable reports whether `ask` has something to synthesize
// with: an explicitly configured provider or an API key in the
// environment. A running Ollama doesn't count until it is configured:
// callers adopt one through qasetup, which ranks it below an agent CLI
// sign-in and a remote, so an unconfigured daemon never preempts those.
// False means callers should adopt a provider, ask the remote, or return
// ErrNoQAProvider.
func QAProviderAvailable() bool {
	if p, _ := FirstEnv(QAProviderChain...); p != "" {
		return true
	}
	return detectProvider() != ""
}

// OllamaModels lists the models a reachable Ollama daemon has pulled.
// An error means the daemon didn't answer within timeout.
func OllamaModels(timeout time.Duration) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	url := strings.TrimRight(ollamaBaseURLFromEnv(), "/") + "/api/tags"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("ollama: %s", resp.Status)
	}
	var tags struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&tags); err != nil {
		return nil, fmt.Errorf("ollama: decode tags: %w", err)
	}
	names := make([]string, 0, len(tags.Models))
	for _, m := range tags.Models {
		names = append(names, m.Name)
	}
	return names, nil
}

// PickOllamaModel chooses a generation model from what Ollama has pulled:
// shmem's default when present, else the first that isn't an embedding
// model. "" means nothing usable is pulled, so pointing shmem at this
// daemon would only produce model-not-found errors.
func PickOllamaModel(models []string) string {
	for _, m := range models {
		if m == DefaultOllamaModel {
			return m
		}
	}
	for _, m := range models {
		if !strings.Contains(strings.ToLower(m), "embed") {
			return m
		}
	}
	return ""
}
