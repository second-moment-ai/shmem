// Package llm — live model discovery.
//
// shmem hard-codes a default model per provider and lets users pin their
// own via SHMEM_QA_MODEL / SHMEM_LLM_MODEL. Both go stale: providers
// retire snapshots on their own schedule, and a shmem release from six
// months ago defaults to whatever was current then. There is exactly one
// authority on what a provider serves *today* — the provider — so ask it
// instead of shipping a table that rots.
//
// Two uses:
//
//  1. Diagnosis. `shmem admin status` and `shmem config show` verify the
//     configured model against the live list, so a dead model shows up as
//     a red line in the doctor output instead of as a 404 on the next read.
//  2. Remediation. When a call fails with model_not_found, the error
//     message names live models ranked by similarity to the dead one.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// ErrListNotSupported is returned by ListModels for providers with no
// enumerable model list (bedrock needs a separate AWS API and IAM
// permission; mock has no models). Callers treat this as "can't verify",
// never as "model is bad".
var ErrListNotSupported = errors.New("provider does not support listing models")

// modelListTimeout bounds discovery. This runs on diagnostic commands
// and on already-failing error paths, so it must never be the reason a
// command hangs.
const modelListTimeout = 5 * time.Second

// maxSuggestions caps how many live model ids an error message names.
// Enough to spot the right family, few enough to stay one line.
const maxSuggestions = 5

// expiryWarnWindow is how far ahead of a scheduled shutdown we start
// telling the user about it. Long enough that a monthly-cadence user
// sees the warning at least twice before the model dies.
const expiryWarnWindow = 120 * 24 * time.Hour

// ModelInfo is one entry from a provider's catalog.
//
// The ShutdownDate field is why this type exists instead of a bare
// string. "Is this model in the provider's list?" turns out NOT to
// answer "can I call this model?" — verified live against OpenAI on
// 2026-08-24:
//
//	GET /v1/models              → includes gpt-5.3-chat-latest
//	GET /v1/models/gpt-5.3-…    → 200, "shutdown_date": "2026-08-10"
//	POST /v1/chat/completions   → 404 model_not_found, "has been deprecated"
//
// That is the exact model whose retirement broke a user's reads, and a
// membership-only check would have called it healthy — reproducing the
// bug one layer down. OpenAI keeps retired models in the catalog with a
// past shutdown_date; Anthropic instead drops them from the listing
// entirely. Handling both is why liveness is (present AND not past its
// shutdown date).
//
// The date is also useful before it passes: a model with a future
// shutdown date is a scheduled outage the user can fix on their own
// schedule instead of ours.
type ModelInfo struct {
	ID string
	// ShutdownDate is when the provider stops serving this model. Zero
	// when the provider publishes no date — which means "no known
	// retirement", not "never".
	ShutdownDate time.Time
}

// Retired reports whether the provider's own shutdown date has passed.
// A retired model is still listed but no longer invokable.
func (m ModelInfo) Retired(now time.Time) bool {
	return !m.ShutdownDate.IsZero() && !now.Before(m.ShutdownDate)
}

// Expiring reports whether this model has a shutdown date that hasn't
// arrived yet — it works today and won't later.
func (m ModelInfo) Expiring(now time.Time) bool {
	return !m.ShutdownDate.IsZero() && now.Before(m.ShutdownDate)
}

// parseShutdownDate reads a provider's "YYYY-MM-DD" retirement date.
// Unparseable or absent values yield the zero time, which reads as "no
// known retirement" — deliberately the benign interpretation, so a
// provider changing its date format can't make shmem start declaring
// working models dead.
func parseShutdownDate(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	if err != nil {
		return time.Time{}
	}
	return t
}

// liveModelNames returns the ids worth suggesting as replacements:
// everything not already retired, with un-dated models ahead of ones on
// a retirement schedule. Suggesting a model that also dies soon is how
// a user ends up back here in two months.
func liveModelNames(infos []ModelInfo, now time.Time) []string {
	var healthy, expiring []string
	for _, m := range infos {
		switch {
		case m.Retired(now):
			continue
		case m.Expiring(now):
			expiring = append(expiring, m.ID)
		default:
			healthy = append(healthy, m.ID)
		}
	}
	return append(healthy, expiring...)
}

// ListModels returns the model ids the provider currently serves.
//
// cfg supplies provider/baseURL/apiKey; empty credentials are resolved
// from the environment exactly as the LLM constructors do, so callers
// don't have to duplicate the key-precedence rules.
func ListModels(ctx context.Context, cfg ProviderConfig) ([]string, error) {
	infos, err := ListModelsDetailed(ctx, cfg)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(infos))
	for _, m := range infos {
		out = append(out, m.ID)
	}
	return out, nil
}

// ListModelsDetailed returns the provider's catalog with retirement
// metadata attached where the provider publishes it.
func ListModelsDetailed(ctx context.Context, cfg ProviderConfig) ([]ModelInfo, error) {
	switch strings.ToLower(cfg.Provider) {
	case "openai", "":
		base := cfg.BaseURL
		if base == "" {
			base = openAIDefaultBaseURL
		}
		return listOpenAICompatible(ctx, base, firstNonEmpty(cfg.APIKey, openAIKey()))

	case "openrouter":
		return listOpenAICompatible(ctx, openRouterBaseURL, firstNonEmpty(cfg.APIKey, openRouterKey()))

	case "anthropic":
		return listAnthropic(ctx, firstNonEmpty(cfg.APIKey, anthropicKey()))

	case "gemini":
		return listGemini(ctx, firstNonEmpty(cfg.APIKey, geminiKey()))

	case "ollama":
		base := cfg.BaseURL
		if base == "" {
			base = ollamaBaseURLFromEnv()
		}
		return listOllama(ctx, base)

	case "bedrock", "mock", ProviderClaudeCLI, ProviderCodexCLI:
		return nil, ErrListNotSupported

	default:
		return nil, fmt.Errorf("unknown provider %q", cfg.Provider)
	}
}

// VerifyModel checks the configured model against the provider's
// catalog. It returns the matched catalog entry plus an error:
//
//   - (info, nil) — the model is invokable right now. info.Expiring
//     reports whether it has a shutdown date coming, which callers
//     should surface as a warning rather than a failure.
//   - (info, *ProviderError{Kind: KindModelNotFound}) — the model is
//     absent from the catalog, or present but past its shutdown date.
//     Both mean reads will fail; alternatives are attached.
//   - (zero, any other error) — verification was impossible (no key,
//     provider unreachable, listing unsupported). Callers must render
//     this as "unverified", never as "broken": a flaky network must not
//     make `shmem admin status` accuse a working config.
//
// The retired-but-listed case is not hypothetical — it's the exact
// failure that motivated this code. See ModelInfo.
func VerifyModel(ctx context.Context, cfg ProviderConfig) (ModelInfo, error) {
	model := cfg.Model
	if model == "" {
		model = DefaultModelForRole(cfg.Provider, cfg.Role)
	}
	catalog, err := ListModelsDetailed(ctx, cfg)
	if err != nil {
		return ModelInfo{}, err
	}
	if len(catalog) == 0 {
		return ModelInfo{}, fmt.Errorf("%s returned an empty model list", cfg.Provider)
	}

	now := time.Now()
	dead := func(detail string, found ModelInfo) (ModelInfo, error) {
		return found, &ProviderError{
			Provider: cfg.Provider,
			Model:    model,
			Role:     cfg.Role,
			Kind:     KindModelNotFound,
			Detail:   detail,
			Alt:      rankAlternatives(model, liveModelNames(catalog, now), maxSuggestions, DefaultModelForRole(cfg.Provider, cfg.Role)),
		}
	}

	for _, m := range catalog {
		if !modelNamesMatch(m.ID, model) {
			continue
		}
		if m.Retired(now) {
			return dead(fmt.Sprintf("%s retired this model on %s; it is still listed in the catalog but no longer invokable",
				cfg.Provider, m.ShutdownDate.Format("2006-01-02")), m)
		}
		return m, nil
	}
	return dead(fmt.Sprintf("not present in %s's model catalog (%d models)", cfg.Provider, len(catalog)), ModelInfo{})
}

// modelNamesMatch compares a live id to a configured one, tolerating the
// two naming quirks that would otherwise produce false "dead model"
// verdicts:
//
//	ollama    `ollama list` reports "qwen2.5:1.5b" but tags may carry an
//	          implicit ":latest" on either side.
//	bedrock   ids are prefixed with a region partition ("us.anthropic.…"),
//	          which the first-party list never shows.
func modelNamesMatch(live, want string) bool {
	norm := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		s = strings.TrimSuffix(s, ":latest")
		for _, rp := range []string{"us.", "eu.", "apac."} {
			s = strings.TrimPrefix(s, rp)
		}
		return s
	}
	return norm(live) == norm(want)
}

// suggestAlternatives fetches live models for an already-failed call and
// ranks them against the dead name. Best-effort by design: on any
// failure the error message simply omits the suggestion line rather than
// compounding one failure with another.
//
// Set SHMEM_NO_MODEL_PROBE=1 to skip the lookup entirely — useful in
// offline environments and in tests that assert on exact error text.
func suggestAlternatives(p providerIdentity) []string {
	if os.Getenv("SHMEM_NO_MODEL_PROBE") != "" {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), modelListTimeout)
	defer cancel()
	catalog, err := ListModelsDetailed(ctx, ProviderConfig{
		Provider: p.provider,
		BaseURL:  p.baseURL,
		APIKey:   p.apiKey,
	})
	if err != nil || len(catalog) == 0 {
		return nil
	}
	// Drop already-retired models: suggesting one of those as the fix
	// for a retired model is how a user ends up back here next quarter.
	live := liveModelNames(catalog, time.Now())
	if len(live) == 0 {
		return nil
	}
	return rankAlternatives(p.model, live, maxSuggestions, DefaultModelForRole(p.provider, p.role))
}

// --- per-provider listing ---

// listOpenAICompatible reads GET {base}/models, the shape OpenAI defined
// and every OpenAI-compatible host (OpenRouter, Together, Groq, vLLM)
// copied.
func listOpenAICompatible(ctx context.Context, baseURL, apiKey string) ([]ModelInfo, error) {
	if apiKey == "" {
		return nil, errors.New("no API key available to list models")
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
			// ShutdownDate ("YYYY-MM-DD") is OpenAI's retirement date.
			// Load-bearing: OpenAI keeps retired models in this listing
			// with a past shutdown_date, so presence in the catalog is
			// NOT proof a model can be invoked. See ModelInfo.
			ShutdownDate string `json:"shutdown_date"`
		} `json:"data"`
	}
	if err := getJSON(ctx, strings.TrimRight(baseURL, "/")+"/models", map[string]string{
		"Authorization": "Bearer " + apiKey,
	}, &payload); err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID != "" {
			out = append(out, ModelInfo{ID: m.ID, ShutdownDate: parseShutdownDate(m.ShutdownDate)})
		}
	}
	return out, nil
}

func listAnthropic(ctx context.Context, apiKey string) ([]ModelInfo, error) {
	if apiKey == "" {
		return nil, errors.New("no API key available to list models")
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := getJSON(ctx, "https://api.anthropic.com/v1/models?limit=100", map[string]string{
		"x-api-key":         apiKey,
		"anthropic-version": anthropicAPIVersion,
	}, &payload); err != nil {
		return nil, err
	}
	// Anthropic publishes no retirement date on this endpoint, but it
	// also drops retired models from the listing outright — so for this
	// provider, presence in the catalog IS the liveness signal.
	out := make([]ModelInfo, 0, len(payload.Data))
	for _, m := range payload.Data {
		if m.ID != "" {
			out = append(out, ModelInfo{ID: m.ID})
		}
	}
	return out, nil
}

func listGemini(ctx context.Context, apiKey string) ([]ModelInfo, error) {
	if apiKey == "" {
		return nil, errors.New("no API key available to list models")
	}
	var payload struct {
		Models []struct {
			Name      string   `json:"name"`
			Supported []string `json:"supportedGenerationMethods"`
		} `json:"models"`
	}
	if err := getJSON(ctx, geminiCanonicalBaseURL+"/models?pageSize=200&key="+apiKey, nil, &payload); err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(payload.Models))
	for _, m := range payload.Models {
		// Gemini lists embedding and tuning-only models alongside chat
		// models; keep only what we could actually generate with, so a
		// suggestion list can't recommend an embedding model.
		if len(m.Supported) > 0 && !containsString(m.Supported, "generateContent") {
			continue
		}
		if name := strings.TrimPrefix(m.Name, "models/"); name != "" {
			out = append(out, ModelInfo{ID: name})
		}
	}
	return out, nil
}

func listOllama(ctx context.Context, baseURL string) ([]ModelInfo, error) {
	var payload struct {
		Models []struct {
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if err := getJSON(ctx, strings.TrimRight(baseURL, "/")+"/api/tags", nil, &payload); err != nil {
		return nil, err
	}
	out := make([]ModelInfo, 0, len(payload.Models))
	for _, m := range payload.Models {
		name := m.Name
		if name == "" {
			name = m.Model
		}
		if name != "" {
			out = append(out, ModelInfo{ID: name})
		}
	}
	return out, nil
}

// getJSON issues a bounded GET and decodes JSON. Response size is capped
// the same way the generation paths cap theirs — OpenRouter's model list
// alone is several hundred entries.
func getJSON(ctx context.Context, url string, headers map[string]string, out any) error {
	reqCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		reqCtx, cancel = context.WithTimeout(ctx, modelListTimeout)
		defer cancel()
	}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("model list request returned HTTP %d: %s", resp.StatusCode, trimDetail(string(body)))
	}
	return json.Unmarshal(body, out)
}

func containsString(hay []string, needle string) bool {
	for _, h := range hay {
		if h == needle {
			return true
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}
