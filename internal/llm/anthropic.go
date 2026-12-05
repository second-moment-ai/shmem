// Package llm — AnthropicLLM: LLM interface using the Anthropic API.
package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	anthropic "github.com/anthropics/anthropic-sdk-go"
	"github.com/anthropics/anthropic-sdk-go/option"
	"github.com/anthropics/anthropic-sdk-go/packages/param"
)

// AnthropicLLM implements LLM using the Anthropic Messages API.
type AnthropicLLM struct {
	BaseLLM
	Model      string
	MaxTokens  int
	MaxRetries int
	client     anthropic.Client

	// Provider distinguishes first-party Anthropic from Bedrock, which
	// reuses this type wholesale. It only affects diagnostics, but
	// "anthropic rejected your model" points a Bedrock user at the wrong
	// console — and on Bedrock the fix (an inference-profile prefix) is
	// different from the first-party one.
	Provider string
	// Role is which shmem slot this client fills (QA vs routing).
	Role Role

	// fallbackModel, when set, replaces Model once if the provider refuses
	// Model itself (no access, unknown id). Only the Bedrock and Vertex
	// defaults set it: both gate newer Claude models per account or
	// project (and Vertex per location), and those without them should
	// still get a working default.
	fallbackModel string
	mu            sync.Mutex
}

// model returns the model to call, which a fallback can change.
func (a *AnthropicLLM) model() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.Model
}

// fallBack switches to fallbackModel after a refusal of from, at most once,
// and reports whether a retry should follow.
func (a *AnthropicLLM) fallBack(from string, pe *ProviderError) bool {
	if !refusesModel(pe) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.Model != from {
		return true // another call already switched
	}
	if a.fallbackModel == "" {
		return false
	}
	fmt.Fprintf(os.Stderr, "shmem: %s refused the default model %s; using %s instead. Set SHMEM_QA_MODEL / SHMEM_LLM_MODEL to choose a model.\n", pe.Provider, from, a.fallbackModel)
	a.Model, a.fallbackModel = a.fallbackModel, ""
	return true
}

// refusesModel reports whether pe is the provider refusing the model
// itself (unknown id, or an account without access to it), as opposed to
// bad credentials, an account-wide quota or a transient failure.
//
// Vertex counts quota per base model, and a project starts at zero for a
// partner model until someone asks Google for more. A project with quota
// only for the fallback is told "Quota exceeded for …
// online_prediction_requests_per_base_model with base model: …" on every
// call to the default, so that 429 counts as a refusal of the model.
func refusesModel(pe *ProviderError) bool {
	if pe.Kind == KindModelNotFound {
		return true
	}
	d := strings.ToLower(pe.Detail)
	return strings.Contains(d, "access to the model") || strings.Contains(d, "accessdeniedexception") ||
		strings.Contains(d, "online_prediction_requests_per_base_model")
}

// identity bundles the fields the error constructors need.
func (a *AnthropicLLM) identity() providerIdentity {
	p := a.Provider
	if p == "" {
		p = "anthropic"
	}
	return providerIdentity{
		provider: p,
		model:    a.model(),
		role:     a.Role,
		apiKey:   anthropicKey(),
	}
}

// AnthropicClientOptions returns the options every first-party Anthropic
// client is built with, applied on top of what the SDK reads from the
// environment. apiKey, when non-empty, is used as the key; otherwise
// SHMEM_ANTHROPIC_KEY is, and failing that the SDK's own ANTHROPIC_API_KEY.
// Call it right before anthropic.NewClient.
//
// The SDK takes ANTHROPIC_BASE_URL whenever the variable is defined, so a
// defined-but-blank one (`ANTHROPIC_BASE_URL=` in an env file, or
// `${ANTHROPIC_BASE_URL:-}` passed through by a container setup) becomes the
// endpoint and every request fails with `unsupported protocol scheme ""`.
// Blank means unset, so the variable is removed from the process
// environment. Overriding it with an explicit base URL is not enough: the
// SDK's own option runs first, and fails outright on a value it cannot
// parse, such as the "\r" a CRLF env file leaves behind.
func AnthropicClientOptions(apiKey string) []option.RequestOption {
	if v, ok := os.LookupEnv("ANTHROPIC_BASE_URL"); ok && strings.TrimSpace(v) == "" {
		_ = os.Unsetenv("ANTHROPIC_BASE_URL")
	}
	opts := []option.RequestOption{option.WithMaxRetries(3)}
	if apiKey == "" {
		apiKey = os.Getenv("SHMEM_ANTHROPIC_KEY")
	}
	if apiKey != "" {
		opts = append(opts, option.WithAPIKey(apiKey))
	}
	return opts
}

// NewAnthropicLLM creates a new AnthropicLLM client.
// model defaults to DefaultAnthropicModel. maxTokens defaults to 512.
// Reads API key from SHMEM_ANTHROPIC_KEY first, then falls back to ANTHROPIC_API_KEY.
func NewAnthropicLLM(model string, maxTokens int) (*AnthropicLLM, error) {
	if model == "" {
		model = DefaultAnthropicModel
	}
	if maxTokens <= 0 {
		maxTokens = DefaultRoutingMaxTokens
	}

	client := anthropic.NewClient(AnthropicClientOptions("")...)

	a := &AnthropicLLM{
		Model:      model,
		MaxTokens:  maxTokens,
		MaxRetries: 3,
		Provider:   "anthropic",
		client:     client,
	}
	a.BaseLLM = BaseLLM{
		Call:             a.call,
		SummaryChunkSize: 25,
		SummaryTruncate:  200,
	}
	return a, nil
}

// call makes a single request to the Anthropic API with retry logic.
func (a *AnthropicLLM) call(prompt string, _ bool) (string, error) {
	c, err := a.Complete(prompt)
	return c.Text, err
}

// Complete is Generate plus whether the answer stopped at MaxTokens.
func (a *AnthropicLLM) Complete(prompt string) (Completion, error) {
	return a.complete(prompt, a.MaxTokens)
}

// CompleteWithLimit is Complete under an output limit of maxTokens in
// place of MaxTokens, for this call only.
func (a *AnthropicLLM) CompleteWithLimit(prompt string, maxTokens int) (Completion, error) {
	if maxTokens <= 0 {
		maxTokens = a.MaxTokens
	}
	return a.complete(prompt, maxTokens)
}

func (a *AnthropicLLM) complete(prompt string, maxTokens int) (Completion, error) {
	var lastErr error
	for attempt := range a.MaxRetries {
		model := a.model()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		msg, err := a.client.Messages.New(ctx, anthropic.MessageNewParams{
			Model:     anthropic.Model(model),
			MaxTokens: int64(maxTokens),
			// Some Anthropic models (opus-4-7 and presumably future
			// extended-thinking models) reject explicit temperature with
			// a 400. anthropicTemperature returns the SDK's zero-value
			// Opt for those, which omits the field from the wire request.
			Temperature: anthropicTemperature(model, 0.0),
			Messages: []anthropic.MessageParam{
				anthropic.NewUserMessage(anthropic.NewTextBlock(prompt)),
			},
			// An explicit timeout, matching ctx, skips the SDK's guess at
			// generation time, which rejects a non-streaming request whose
			// max_tokens (a raised SHMEM_QA_MAX_TOKENS) it expects to run
			// past 10 minutes.
		}, option.WithRequestTimeout(5*time.Minute))
		cancel()

		if err != nil {
			pe := a.classify(err)
			// Only retry transient failures. A deterministic 4xx (a 400
			// "prompt is too long", a 401 bad key, a 422 bad request) will
			// fail identically every time — retrying it just triples the
			// latency before surfacing the same error. This loop also sits
			// on top of the SDK's own 3 retries, so a dead model name cost
			// up to 9 requests before surfacing an answer that was never
			// going to change.
			//
			// Two independent signals say "stop", and we honor either:
			// the classified kind (dead model, bad key, exhausted quota —
			// which also covers Bedrock's AWS-shaped errors, where there
			// is no HTTP status to read) and the raw status check (any
			// deterministic 4xx). Returning pe rather than the bare error
			// means the caller gets the remediation attached.
			if a.fallBack(model, pe) {
				return a.complete(prompt, maxTokens)
			}
			if pe.Kind.Terminal() || !anthropicRetryable(err) {
				return Completion{}, pe
			}
			lastErr = pe
			if attempt < a.MaxRetries-1 {
				time.Sleep(time.Duration(1<<uint(attempt)) * time.Second)
				continue
			}
			return Completion{}, fmt.Errorf("%s API call failed after %d attempts: %w", a.identity().provider, a.MaxRetries, lastErr)
		}

		return Completion{
			Text: strings.TrimSpace(FirstTextBlock(msg.Content)),
			// model_context_window_exceeded: input plus output reached
			// the context window before max_tokens did. Still a cut.
			Truncated: msg.StopReason == anthropic.StopReasonMaxTokens ||
				msg.StopReason == anthropic.StopReasonModelContextWindowExceeded,
			MaxTokens: maxTokens,
		}, nil
	}
	return Completion{}, fmt.Errorf("%s API call failed after %d attempts: %w", a.identity().provider, a.MaxRetries, lastErr)
}

// classify converts an SDK error into a ProviderError.
//
// Two shapes arrive here. First-party Anthropic returns *anthropic.Error
// with an HTTP status and a JSON body, which classifies like any other
// provider. Bedrock surfaces AWS API errors (ValidationException,
// ResourceNotFoundException, AccessDeniedException) with no status we can
// read, so fall back to matching the message — which is also how the
// "bare foundation-model ID instead of an inference profile" mistake
// shows up.
func (a *AnthropicLLM) classify(err error) *ProviderError {
	id := a.identity()

	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		pe := httpProviderError(id, apiErr.StatusCode, apiErr.RawJSON(), "")
		pe.Err = err
		return pe
	}

	lower := strings.ToLower(err.Error())
	kind := KindUnknown
	switch {
	case strings.Contains(lower, "validationexception"),
		strings.Contains(lower, "resourcenotfound"),
		strings.Contains(lower, "model identifier is invalid"),
		strings.Contains(lower, "on-demand throughput isn't supported"):
		kind = KindModelNotFound
	case strings.Contains(lower, "accessdenied"),
		strings.Contains(lower, "expiredtoken"),
		strings.Contains(lower, "unrecognizedclient"),
		strings.Contains(lower, "no valid credential"),
		// Google's token endpoint, when the ADC login has expired or
		// needs reauthentication: only a new login fixes it.
		strings.Contains(lower, "invalid_grant"):
		kind = KindAuth
	case strings.Contains(lower, "throttling"):
		kind = KindRateLimit
	}
	pe := &ProviderError{
		Provider: id.provider,
		Model:    id.model,
		Role:     id.role,
		Kind:     kind,
		Detail:   err.Error(),
		Err:      err,
	}
	if kind == KindModelNotFound {
		pe.Alt = suggestAlternatives(id)
	}
	return pe
}

// anthropicRetryable reports whether an API error is worth retrying. HTTP 429
// (rate limit) and 5xx (server-side) are transient; a network/timeout error
// (no HTTP status attached) is also transient. Any other 4xx is deterministic
// — the same request will fail the same way — so we fail fast.
func anthropicRetryable(err error) bool {
	var apiErr *anthropic.Error
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode == 429 || apiErr.StatusCode >= 500
	}
	// Non-API error (dial/timeout/EOF): transient, retry.
	return true
}

// FirstTextBlock returns the text of the first "text"-typed block in an
// Anthropic response's content array. Content[0] is NOT always the answer:
// models that run extended thinking unconditionally (Claude Fable/Mythos)
// always emit a leading "thinking" block before the "text" block. Content is
// a flattened union type, so a thinking block's .Text field is the zero
// value (empty string) — blindly reading Content[0].Text silently returns ""
// for these models instead of erroring, which looks like a model failure
// rather than the response-parsing bug it actually is.
func FirstTextBlock(content []anthropic.ContentBlockUnion) string {
	for _, block := range content {
		if block.Type == "text" {
			return block.Text
		}
	}
	return ""
}

// anthropicTemperature wraps a float64 in the SDK's Opt type for normal
// models, or returns the zero Opt (which serializes to omitted) for models
// that reject explicit `temperature`. This started as an extended-thinking-
// only quirk (opus-4-7, fable-5, mythos-5) but opus-4-8 and sonnet-5 — not
// extended-thinking models themselves — now 400 on it too, with the API
// error "`temperature` is deprecated for this model" (confirmed live via a
// failed batch run, 2026-07-21). Anthropic appears to be deprecating the
// parameter more broadly across newest-generation models, not just
// extended-thinking ones, so expect this list to need bumping again.
//
// It needed bumping again on 2026-09-14: opus-5 rejects it too (confirmed
// live against the Messages API). fable-5-1 needs no entry — the
// "claude-fable-5" prefix already covers it. Read the list as "every model
// from opus-4-7 onward", not as a set of individual quirks.
//
// And again on 2026-10-15 for haiku-5 (confirmed live against the Messages
// API). The 5.5 refresh was almost covered for free, since opus-5-5 and
// sonnet-5-5 prefix-match the opus-5 and sonnet-5 entries, but haiku had no
// 5-series entry at all and so was the one current model still sending the
// field. Entries are deliberately the family prefix ("claude-haiku-5", not
// "claude-haiku-5-5") so a point release or a dated id needs no further bump.
func anthropicTemperature(model string, value float64) param.Opt[float64] {
	if anthropicSupportsTemperature(model) {
		return param.NewOpt(value)
	}
	return param.Opt[float64]{}
}

// SupportsTemperature reports whether an Anthropic model accepts an explicit
// `temperature`. Exported because the benchmarks package needs the same
// answer and cannot see the unexported name: it used to keep a hand-copied
// deny-list instead, the two drifted, and on 2026-09-14 that cost a full
// 500-request Opus 5 batch — 50 minutes of Batch API latency, every request
// 400ing, because this list had been updated and the copy had not. One list.
func SupportsTemperature(model string) bool {
	return anthropicSupportsTemperature(model)
}

func anthropicSupportsTemperature(model string) bool {
	// Normalize Bedrock model IDs to the bare first-party ID so the deny-list
	// matches: strip a cross-region inference-profile prefix (us., eu., global., …)
	// then the `anthropic.` provider prefix. A first-party ID is unchanged.
	m := model
	for _, rp := range bedrockProfilePrefixes {
		m = strings.TrimPrefix(m, rp)
	}
	m = strings.TrimPrefix(m, "anthropic.")

	deniedPrefixes := []string{
		"claude-opus-4-7",
		"claude-opus-4-8",
		"claude-opus-5",
		"claude-sonnet-5",
		"claude-fable-5",
		"claude-mythos-5",
		"claude-haiku-5",
	}
	for _, p := range deniedPrefixes {
		if strings.HasPrefix(m, p) {
			return false
		}
	}
	return true
}
