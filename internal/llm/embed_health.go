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
	// Pending is set on a note for a model that is on its way: downloading,
	// or downloading on the next recall. Install marks only these, and a
	// working embedder, as fine.
	Pending bool
	// Info is a remark on a working embedder that status and install
	// show and nothing warns about, such as a provider inferred because
	// SHMEM_EMBED_PROVIDER is unset.
	Info string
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
	return embedHealthWith(cfg, now, true)
}

// embedHealthWith grades cfg. With runtime off, the last embedding call's
// failure is left out: only what the configuration and disk say counts.
func embedHealthWith(cfg EmbedConfig, now time.Time, runtime bool) EmbedHealth {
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
	// inferred adds, to a warning, where the provider came from when
	// SHMEM_EMBED_PROVIDER is unset: the likeliest cause is that the
	// fallback picked the wrong one.
	inferred := func(h EmbedHealth) EmbedHealth {
		if cfg.InferredFrom != "" {
			h.Problem += inferredSuffix(cfg)
		}
		return h
	}
	if !EmbedProviderSupported(cfg.Provider) {
		return inferred(EmbedHealth{Level: EmbedWarn, Label: label,
			Problem: fmt.Sprintf("provider %q has no embeddings API", cfg.Provider),
			Fix:     "Set SHMEM_EMBED_PROVIDER=potion, ollama or openai"})
	}
	e, err := embedderFor(cfg)
	if e == nil {
		problem := "the embedder could not be created"
		if err != nil {
			problem = cleanEmbedErr(err.Error())
		}
		fix := fixVars
		if strings.EqualFold(cfg.Provider, "openai") {
			// The usual cause is a missing key; say where it goes.
			fix = embedFailureFix(cfg.Provider)
		}
		return inferred(EmbedHealth{Level: EmbedWarn, Label: label, Problem: problem, Fix: fix})
	}
	if err := LastEmbedFailure(e.ModelID()); runtime && err != nil {
		return inferred(EmbedHealth{Level: EmbedWarn, Label: label, Problem: err.Error(), Fix: embedFailureFix(cfg.Provider)})
	}
	if !EmbedderReady(e) {
		return notReadyHealth(cfg, label, e, now)
	}
	h := EmbedHealth{Level: EmbedOK, Label: label}
	if cfg.InferredFrom != "" {
		h.Info = fmt.Sprintf("SHMEM_EMBED_PROVIDER is unset, so the provider came from %s", cfg.InferredFrom)
	}
	return h
}

// notReadyHealth grades a POTION model that is not on disk. A configured
// model that can't arrive (download off, cache unwritable) warns, and so
// does one whose background download has had time to finish and hasn't.
// The default model is a note in every case: nobody chose it, and recall
// still works on keywords.
func notReadyHealth(cfg EmbedConfig, label string, e Embedder, now time.Time) EmbedHealth {
	const fix = "Run `shmem admin embed` to download it and see any error, put the model files under GO_POTION_HOME, or set SHMEM_EMBED_MODEL=off for keyword-only"
	level := EmbedWarn
	if cfg.Default {
		level = EmbedNote
	}
	switch {
	case !AutoFetchAllowed():
		return EmbedHealth{Level: level, Label: label,
			Problem: "the model is not downloaded and SHMEM_EMBED_DOWNLOAD turns downloads off", Fix: fix}
	case !potionCacheWritableCached(now):
		return EmbedHealth{Level: level, Label: label,
			Problem: "the model is not downloaded and the model cache is not writable",
			Fix:     "Set GO_POTION_HOME to a writable directory, then run `shmem admin embed`, or set SHMEM_EMBED_MODEL=off for keyword-only"}
	}
	if !FetcherRegistered() {
		// Nothing downloads it in this process (an HTTP server with the
		// default model): saying it is downloading would have the
		// operator wait for nothing.
		return EmbedHealth{Level: EmbedNote, Label: label,
			Problem: "the model is not downloaded; recall is keyword-only until it is",
			Fix:     "Run `shmem admin embed` with this process's environment to download it"}
	}
	var at time.Time
	retry := fetchRetry
	if p, ok := e.(interface{ Model() string }); ok {
		at, retry = LastFetchAttempt(p.Model())
	}
	age := now.Sub(at)
	switch {
	case at.IsZero() || age >= retry:
		// No download yet, or the last one is old enough that the next
		// recall starts another.
		return EmbedHealth{Level: EmbedNote, Label: label, Pending: true,
			Problem: "the model is not downloaded; it downloads in the background on the next recall, and recall is keyword-only until it arrives"}
	case !cfg.Default && age >= configuredFetchGrace:
		// No elapsed time in the text: warnings print once per distinct
		// message, and a minute count would make each one new.
		return EmbedHealth{Level: EmbedWarn, Label: label,
			Problem: "the model is not downloaded; a background download started and hasn't finished (offline?)",
			Fix:     fix}
	}
	return EmbedHealth{Level: EmbedNote, Label: label, Pending: true,
		Problem: "the model is downloading in the background; recall is keyword-only until it arrives"}
}

// writableCheckTTL is how long a model-cache writability check stands.
// The check writes a file, and recall asks on every call while the model
// is missing.
const writableCheckTTL = time.Minute

var (
	writableMu  sync.Mutex
	writableAt  time.Time
	writableDir string
	writableOK  bool
)

// potionCacheWritableCached is PotionCacheWritable, checked again after
// writableCheckTTL or when the cache directory changes.
func potionCacheWritableCached(now time.Time) bool {
	dir, _ := potionCacheDir()
	writableMu.Lock()
	defer writableMu.Unlock()
	if writableAt.IsZero() || dir != writableDir || now.Sub(writableAt) >= writableCheckTTL || now.Before(writableAt) {
		writableOK = PotionCacheWritable()
		writableAt, writableDir = now, dir
	}
	return writableOK
}

// resetWritableCache forgets the cached writability check (tests).
func resetWritableCache() {
	writableMu.Lock()
	writableAt = time.Time{}
	writableMu.Unlock()
}

// maxEmbedErrLen bounds an embedding error in a warning or note. Provider
// errors can carry a whole response body.
const maxEmbedErrLen = 200

// cleanEmbedErr puts an error on one line (a blank line would end an agent
// note early) and cuts it to maxEmbedErrLen runes.
func cleanEmbedErr(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxEmbedErrLen {
		s = string(r[:maxEmbedErrLen]) + "…"
	}
	return s
}

// cleanErr is an error whose text went through cleanEmbedErr; errors.Is
// and errors.As still see the original.
type cleanErr struct{ err error }

func (c cleanErr) Error() string { return cleanEmbedErr(c.err.Error()) }
func (c cleanErr) Unwrap() error { return c.err }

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
// the user chose can't apply. Called wherever a process sets up recall. A
// failing embedding call is left to the index, which warns once per outage.
func WarnEmbedConfig() {
	if h := embedHealthWith(EmbedConfigFromEnv(), time.Now(), false); h.Level == EmbedWarn {
		warn.Warnf("embedding", "%s", h.Message())
	}
}

// EmbedFailureWarning is the warning for an embedding call that failed:
// what failed, that recall is keyword-only, and the configured provider's
// usual fix.
func EmbedFailureWarning(what string, err error) string {
	cfg := EmbedConfigFromEnv()
	msg := fmt.Sprintf("%s: %s", what, cleanEmbedErr(err.Error()))
	if cfg.InferredFrom != "" {
		msg += inferredSuffix(cfg)
	}
	msg += "; " + KeywordOnly
	if fix := embedFailureFix(cfg.Provider); fix != "" {
		msg += ". " + fix
	}
	return msg
}

// inferredSuffix says where an inferred embedding provider came from.
func inferredSuffix(cfg EmbedConfig) string {
	return fmt.Sprintf(" (SHMEM_EMBED_PROVIDER is unset, so the provider came from %s)", cfg.InferredFrom)
}

var (
	embedFailMu  sync.Mutex
	embedFails   = map[string]error{}
	embedOutages uint64
)

// EmbedOutageCount is how many embedding outages (failures with none
// recorded before) this process has seen, so a surface that reports one
// once can tell a new outage from the one it reported.
func EmbedOutageCount() uint64 {
	embedFailMu.Lock()
	defer embedFailMu.Unlock()
	return embedOutages
}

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
	embedFails[modelID] = cleanErr{err}
	if prev == nil {
		embedOutages++
	}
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

// StartupProbeTimeout bounds the probe a long-running process (the MCP
// server, the dashboard) sends its HTTP embedder at start.
const StartupProbeTimeout = 30 * time.Second

// ProbeResult is what ProbeConfiguredEmbedder found.
type ProbeResult struct {
	// Ran is false when there was nothing to probe (off, POTION, or a
	// configuration that already warns).
	Ran bool
	// Answered is false when the embedder gave no answer in time.
	Answered bool
	Err      error
}

// ProbeConfiguredEmbedder asks a configured HTTP embedder (Ollama, OpenAI)
// to embed one string and records the result, so a server that is down
// shows in stats and the dashboard before the first recall hits it.
// POTION is local and not probed: loading it would wait on a download.
// With warnNew, a failure that starts an outage warns on stderr as a
// failing recall would, since that recall will now find it recorded and
// stay quiet.
func ProbeConfiguredEmbedder(timeout time.Duration, warnNew bool) ProbeResult {
	cfg := EmbedConfigFromEnv()
	if cfg.Off || strings.EqualFold(cfg.Provider, "potion") || EmbedHealthFor(cfg).Level != EmbedOK {
		return ProbeResult{}
	}
	e := EmbedderFromEnv()
	if e == nil {
		return ProbeResult{}
	}
	probed, err := ProbeEmbedder(e, timeout)
	if probed && RecordEmbedResult(e.ModelID(), err) && warnNew {
		warn.Repeatf("embedding", "%s", EmbedFailureWarning("the embedder failed", err))
	}
	return ProbeResult{Ran: true, Answered: probed, Err: err}
}

// IsDefaultPotionModel reports whether name resolves to the default POTION
// model, under any of the names it is accepted by.
func IsDefaultPotionModel(name string) bool {
	m, ok := potionModels[strings.ToLower(name)]
	return ok && m == potionModels[strings.ToLower(DefaultPotionModel)]
}
