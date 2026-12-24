package llm

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// KeywordOnly is what a broken embedder means for recall, appended to
// every embedding warning so it reads the same on each surface.
const KeywordOnly = "semantic search is off; recall is keyword-only"

// EmbedLevel grades the embedding index's state.
type EmbedLevel int

const (
	// EmbedOK: the embedder is configured and, as far as is known, works.
	EmbedOK EmbedLevel = iota
	// EmbedNote: embeddings are off or not ready, but nobody configured
	// something that fails: the index was turned off, or the default
	// model is still downloading. Status shows it; nothing warns.
	EmbedNote
	// EmbedWarn: a setting the user chose can't apply. Every surface
	// warns.
	EmbedWarn
)

// EmbedHealth is the embedding index's state, for every surface that
// reports it (CLI warnings, status, install, MCP results and stats, the
// dashboard, server logs), so they all say the same thing.
type EmbedHealth struct {
	Level EmbedLevel
	// Label is provider/model (", default" when nothing was configured),
	// or "off".
	Label string
	// Problem says what is wrong, or for EmbedNote what state it is in.
	// Empty for EmbedOK.
	Problem string
	// Fix says what to change, when there is something to say.
	Fix string
}

// Message is the one-line warning: the problem, what it means for recall,
// and the fix.
func (h EmbedHealth) Message() string {
	if h.Level == EmbedOK {
		return ""
	}
	msg := "embeddings (" + h.Label + "): " + h.Problem
	if h.Label == "off" {
		msg = "embeddings: " + h.Problem
	}
	if h.Level == EmbedWarn {
		msg += "; " + KeywordOnly
	}
	if h.Fix != "" {
		msg += ". " + h.Fix
	}
	return msg
}

// LevelName is the level as a JSON-friendly word: ok, note or warn.
func (h EmbedHealth) LevelName() string {
	switch h.Level {
	case EmbedNote:
		return "note"
	case EmbedWarn:
		return "warn"
	}
	return "ok"
}

// EmbedHTTPTimeout bounds one call to an HTTP embedder (Ollama, OpenAI). A
// server that accepts the connection and never answers costs a recall this
// long per embedding call.
const EmbedHTTPTimeout = 2 * time.Minute

// configuredFetchGrace is how long a configured POTION model may take to
// arrive after a background download starts before its absence warns:
// past it, the download has most likely failed (offline, blocked).
const configuredFetchGrace = 5 * time.Minute

// EmbedHealthFromEnv reports the configured embedder's state without
// network: the configuration, whether the embedder could be built, whether
// its model is on disk, and the last embedding call's result in this
// process (see RecordEmbedResult).
func EmbedHealthFromEnv() EmbedHealth {
	return embedHealth(EmbedConfigFromEnv(), time.Now())
}

// EmbedHealthFor is EmbedHealthFromEnv for a given configuration.
func EmbedHealthFor(cfg EmbedConfig) EmbedHealth {
	return embedHealth(cfg, time.Now())
}

func embedHealth(cfg EmbedConfig, now time.Time) EmbedHealth {
	const fixVars = "Check SHMEM_EMBED_MODEL and SHMEM_EMBED_PROVIDER, or set SHMEM_EMBED_MODEL=off to turn embeddings off"
	switch {
	case cfg.Off && cfg.Misconfigured:
		return EmbedHealth{Level: EmbedWarn, Label: "off", Problem: cfg.Reason}
	case cfg.Off:
		return EmbedHealth{Level: EmbedNote, Label: "off", Problem: "off (" + cfg.Reason + ")"}
	}
	label := cfg.Label()
	if cfg.Default {
		label += ", default"
	}
	if !EmbedProviderSupported(cfg.Provider) {
		h := EmbedHealth{Level: EmbedWarn, Label: label,
			Problem: fmt.Sprintf("provider %q has no embeddings API", cfg.Provider),
			Fix:     "Set SHMEM_EMBED_PROVIDER=potion, ollama or openai"}
		if cfg.InferredFrom != "" {
			h.Problem += fmt.Sprintf(" (SHMEM_EMBED_PROVIDER is unset, so it came from %s)", cfg.InferredFrom)
		}
		return h
	}
	e, err := embedderFor(cfg)
	if e == nil {
		problem := "the embedder could not be created"
		if err != nil {
			problem = err.Error()
		}
		return EmbedHealth{Level: EmbedWarn, Label: label, Problem: problem, Fix: fixVars}
	}
	if err := LastEmbedFailure(e.ModelID()); err != nil {
		return EmbedHealth{Level: EmbedWarn, Label: label, Problem: err.Error(), Fix: embedFailureFix(cfg.Provider)}
	}
	if !EmbedderReady(e) {
		return notReadyHealth(cfg, label, e, now)
	}
	return EmbedHealth{Level: EmbedOK, Label: label}
}

// notReadyHealth grades a POTION model that is not on disk. The default
// model arriving in the background is a note. A model that can't arrive
// (download off, cache unwritable) warns, and so does a configured model
// whose download has had time to finish and hasn't.
func notReadyHealth(cfg EmbedConfig, label string, e Embedder, now time.Time) EmbedHealth {
	const fix = "Run `shmem admin embed` to download it and see any error, or put the model files under GO_POTION_HOME"
	switch {
	case !AutoFetchAllowed():
		return EmbedHealth{Level: EmbedWarn, Label: label,
			Problem: "the model is not downloaded and SHMEM_EMBED_DOWNLOAD turns downloads off", Fix: fix}
	case !PotionCacheWritable():
		return EmbedHealth{Level: EmbedWarn, Label: label,
			Problem: "the model is not downloaded and the model cache is not writable",
			Fix:     "Set GO_POTION_HOME to a writable directory, then run `shmem admin embed`"}
	}
	if !cfg.Default {
		if p, ok := e.(interface{ Model() string }); ok {
			if at, _ := LastFetchAttempt(p.Model()); !at.IsZero() && now.Sub(at) >= configuredFetchGrace {
				return EmbedHealth{Level: EmbedWarn, Label: label,
					Problem: fmt.Sprintf("the model is not downloaded; a background download started %s ago and hasn't finished (offline?)",
						now.Sub(at).Round(time.Minute)),
					Fix: fix}
			}
		}
	}
	if !FetcherRegistered() {
		// Nothing downloads it in this process (an HTTP server with the
		// default model): saying it is downloading would have the
		// operator wait for nothing.
		return EmbedHealth{Level: EmbedNote, Label: label,
			Problem: "the model is not downloaded; recall is keyword-only until it is",
			Fix:     "Run `shmem admin embed` with this process's environment to download it"}
	}
	return EmbedHealth{Level: EmbedNote, Label: label,
		Problem: "the model is downloading in the background; recall is keyword-only until it arrives"}
}

// embedFailureFix says where a failing embedder most likely went wrong.
func embedFailureFix(provider string) string {
	switch strings.ToLower(provider) {
	case "ollama":
		return "Check that Ollama is running at SHMEM_OLLAMA_URL and the model is pulled (`ollama pull <model>`)"
	case "openai":
		return "Check OPENAI_API_KEY (or SHMEM_OPENAI_API_KEY), SHMEM_OPENAI_BASE_URL and SHMEM_EMBED_MODEL"
	case "potion":
		return "The model downloads from huggingface.co on first use: run `shmem admin embed` with network access, or set GO_POTION_HOME to a writable directory"
	}
	return ""
}

// InferredProviderNote says which provider SHMEM_EMBED_MODEL was sent to
// when SHMEM_EMBED_PROVIDER is unset, or "" when the provider was set.
func InferredProviderNote(cfg EmbedConfig) string {
	if cfg.InferredFrom == "" || cfg.Off {
		return ""
	}
	return fmt.Sprintf("SHMEM_EMBED_PROVIDER is unset, so SHMEM_EMBED_MODEL=%s goes to %s (from %s); set SHMEM_EMBED_PROVIDER to make this explicit",
		cfg.Model, cfg.Provider, cfg.InferredFrom)
}

// WarnEmbedConfig warns on stderr (through warn.Warnf, so SHMEM_QUIET
// silences it and each message prints once per process) when a setting
// the user chose can't apply, and names an inferred embedding provider.
// Called wherever a process sets up recall.
func WarnEmbedConfig() {
	cfg := EmbedConfigFromEnv()
	if note := InferredProviderNote(cfg); note != "" {
		warn.Warnf("embedding", "%s", note)
	}
	if h := embedHealth(cfg, time.Now()); h.Level == EmbedWarn {
		warn.Warnf("embedding", "%s", h.Message())
	}
}

// EmbedFailureWarning is the warning for an embedding call that failed:
// what failed, that recall is keyword-only, and the configured provider's
// usual fix.
func EmbedFailureWarning(what string, err error) string {
	msg := fmt.Sprintf("%s: %v; %s", what, err, KeywordOnly)
	if fix := embedFailureFix(EmbedConfigFromEnv().Provider); fix != "" {
		msg += ". " + fix
	}
	return msg
}

var (
	embedFailMu sync.Mutex
	embedFails  = map[string]error{}
)

// RecordEmbedResult records how the latest embedding call for modelID
// went: a failure is kept, a success clears it. A model that is still
// downloading (ErrModelNotReady) is not a failure; EmbedHealth reports it
// from disk. Returns true when err starts a failure (none was recorded),
// so the caller warns once per outage rather than once per call or per
// differently worded error.
func RecordEmbedResult(modelID string, err error) bool {
	if errors.Is(err, ErrModelNotReady) {
		return false
	}
	embedFailMu.Lock()
	defer embedFailMu.Unlock()
	if err == nil {
		delete(embedFails, modelID)
		return false
	}
	prev := embedFails[modelID]
	embedFails[modelID] = err
	return prev == nil
}

// LastEmbedFailure returns the failure RecordEmbedResult holds for
// modelID, or nil.
func LastEmbedFailure(modelID string) error {
	embedFailMu.Lock()
	defer embedFailMu.Unlock()
	return embedFails[modelID]
}

// ProbeEmbedder embeds one string, giving up after timeout so a stalled
// provider cannot hang the caller. probed is false on timeout. The
// abandoned call finishes or dies with the process; potion writes its model
// by temp file and rename, so an interrupted download leaves no corrupt
// cache behind.
func ProbeEmbedder(e Embedder, timeout time.Duration) (probed bool, err error) {
	done := make(chan error, 1)
	go func() {
		_, err := e.Embed([]string{"shmem embedder probe"})
		done <- err
	}()
	select {
	case err := <-done:
		return true, err
	case <-time.After(timeout):
		return false, nil
	}
}
