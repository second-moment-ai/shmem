package llm

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The incident these tests exist for: a user pinned SHMEM_QA_MODEL to an
// OpenAI chat snapshot, OpenAI retired it, and every `shmem ask` failed
// with a raw 404 body while `shmem admin status` still said OK. Each
// test below pins one link in the chain that made that debuggable.

func TestClassifyHTTP(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   ErrKind
	}{
		{
			// The literal payload from the reported incident.
			name:   "openai retired model 404",
			status: 404,
			body:   `{"error":{"message":"The model ` + "`gpt-5.3-chat-latest`" + ` does not exist or you do not have access to it.","type":"invalid_request_error","code":"model_not_found"}}`,
			want:   KindModelNotFound,
		},
		{
			name:   "anthropic not_found_error",
			status: 404,
			body:   `{"type":"error","error":{"type":"not_found_error","message":"model: claude-nope-1"}}`,
			want:   KindModelNotFound,
		},
		{
			name:   "gemini not found for api version",
			status: 404,
			body:   `{"error":{"message":"models/gemini-9.9-pro is not found for API version v1beta"}}`,
			want:   KindModelNotFound,
		},
		{
			name:   "ollama model not pulled",
			status: 404,
			body:   `{"error":"model 'qwen9' not found, try pulling it first"}`,
			want:   KindModelNotFound,
		},
		{
			// A 404 with nothing model-shaped in it is a wrong base URL,
			// not a dead model — different fix entirely.
			name:   "bare 404 from a wrong base url",
			status: 404,
			body:   `<html><title>404 Not Found</title></html>`,
			want:   KindEndpoint,
		},
		{
			// Providers sometimes retire a model into a 400.
			name:   "deprecated model surfaced as 400",
			status: 400,
			body:   `{"error":{"message":"The model gpt-old is deprecated and no longer supported"}}`,
			want:   KindModelNotFound,
		},
		{
			// The literal Anthropic payload for sending `temperature` to a
			// model family that has deprecated it. It collides with the
			// "deprecated" model marker, and before the parameter check ran
			// first it was diagnosed as a retired model — a "no such model"
			// headline and a list of replacements, for a live model whose
			// only problem was a field shmem should not have sent.
			name:   "deprecated parameter 400 is not a dead model",
			status: 400,
			body:   `{"type":"error","error":{"type":"invalid_request_error","message":"` + "`temperature`" + ` is deprecated for this model."}}`,
			want:   KindBadRequest,
		},
		{
			// Same complaint without the backticks, since the formatting is
			// not contract.
			name:   "deprecated parameter without backticks",
			status: 400,
			body:   `{"error":{"message":"temperature is deprecated for this model."}}`,
			want:   KindBadRequest,
		},
		{
			// Single quotes are as plausible as backticks from another
			// provider, and mean the same thing.
			name:   "deprecated parameter in single quotes",
			status: 400,
			body:   `{"error":{"message":"'temperature' is deprecated for this model."}}`,
			want:   KindBadRequest,
		},
		{
			// Double quotes around the name arrive backslash-escaped in the
			// raw JSON body, so the character next to the name is a
			// backslash rather than the quote.
			name:   "deprecated parameter in escaped double quotes",
			status: 400,
			body:   `{"error":{"message":"\"temperature\" is deprecated for this model."}}`,
			want:   KindBadRequest,
		},
		{
			// A parameter other than temperature, to pin that the pattern
			// is about request parameters rather than one special-cased name.
			name:   "deprecated top_p is also a parameter complaint",
			status: 400,
			body:   `{"error":{"message":"` + "`top_p`" + ` is deprecated for this model."}}`,
			want:   KindBadRequest,
		},
		{
			name:   "unsupported parameter 400 is not a model problem",
			status: 400,
			body:   `{"error":{"message":"Unsupported parameter: 'max_tokens' is not supported with this model. Use 'max_completion_tokens' instead."}}`,
			want:   KindBadRequest,
		},
		{name: "bad key", status: 401, body: `{"error":{"message":"Incorrect API key provided"}}`, want: KindAuth},
		{
			name:   "403 about model access is a model problem",
			status: 403,
			body:   `{"error":{"message":"Project does not have access to model gpt-5.6-sol"}}`,
			want:   KindModelNotFound,
		},
		{name: "403 without model context is auth", status: 403, body: `{"error":{"message":"Country not supported"}}`, want: KindAuth},
		{name: "quota", status: 429, body: `{"error":{"code":"insufficient_quota"}}`, want: KindQuota},
		{name: "throttle", status: 429, body: `{"error":{"message":"Rate limit reached"}}`, want: KindRateLimit},
		{name: "server", status: 503, body: `overloaded`, want: KindServer},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := classifyHTTP(tc.status, tc.body); got != tc.want {
				t.Errorf("classifyHTTP(%d, %q) = %q, want %q", tc.status, tc.body, got, tc.want)
			}
		})
	}
}

func TestErrKindTerminal(t *testing.T) {
	// Retrying these can never change the answer; retrying the rest can.
	for _, k := range []ErrKind{KindModelNotFound, KindAuth, KindQuota, KindEndpoint, KindBadRequest} {
		if !k.Terminal() {
			t.Errorf("%s should be terminal", k)
		}
	}
	for _, k := range []ErrKind{KindRateLimit, KindServer, KindNetwork, KindUnknown} {
		if k.Terminal() {
			t.Errorf("%s should be retryable", k)
		}
	}
}

// The whole point of the taxonomy: the message must name the variable to
// edit and the file to edit it in. Anything less and the user is back to
// guessing which of shmem's four model-ish env vars is at fault.
func TestProviderErrorMessage_NamesTheVarThatHoldsTheDeadValue(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "gpt-5.3-chat-latest")
	t.Setenv("SHMEM_NO_MODEL_PROBE", "1")

	pe := &ProviderError{
		Provider: "openai",
		Model:    "gpt-5.3-chat-latest",
		Role:     RoleQA,
		Kind:     KindModelNotFound,
		Status:   404,
		Detail:   `{"error":{"code":"model_not_found"}}`,
		Alt:      []string{"gpt-5.6-luna", "gpt-5.6-sol"},
	}
	msg := pe.Error()

	for _, want := range []string{
		"gpt-5.3-chat-latest", // what's broken
		"SHMEM_QA_MODEL",      // which var holds it
		"~/.shmem/.env",       // where to edit
		"gpt-5.6-luna",        // what to use instead
		"HTTP 404",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
}

// SHMEM_QA_MODEL falls back to SHMEM_LLM_MODEL. When the stale value
// lives in the fallback var, telling the user to edit SHMEM_QA_MODEL
// sends them to a variable that isn't set — they edit nothing and the
// bug persists. Name the var actually feeding the dead value.
func TestProviderErrorMessage_QAFallsBackToLLMModelVar(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "")
	t.Setenv("SHMEM_LLM_MODEL", "gpt-4.1-nano")

	pe := &ProviderError{Provider: "openai", Model: "gpt-4.1-nano", Role: RoleQA, Kind: KindModelNotFound}
	msg := pe.Error()
	if !strings.Contains(msg, "SHMEM_LLM_MODEL is set to a model openai does not serve") {
		t.Errorf("should point at SHMEM_LLM_MODEL, the var that actually holds it:\n%s", msg)
	}
}

// When nothing is pinned, the dead model came from shmem's own compiled-in
// default — "edit your config" is wrong advice, "upgrade shmem" is right.
func TestProviderErrorMessage_DefaultModelGoneSaysUpgrade(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "")
	t.Setenv("SHMEM_LLM_MODEL", "")

	pe := &ProviderError{Provider: "openai", Model: DefaultOpenAIModel, Role: RoleQA, Kind: KindModelNotFound}
	msg := pe.Error()
	if !strings.Contains(msg, "built-in default") || !strings.Contains(msg, "shmem upgrade") {
		t.Errorf("should blame shmem's default and suggest upgrading:\n%s", msg)
	}
	// Homebrew left the release pipeline in v0.2.26, so brew advice is
	// dead advice — it would no-op or install something stale. v0.2.30
	// shipped with this wrong, which is why it's pinned now.
	if strings.Contains(msg, "brew") {
		t.Errorf("must not recommend brew — unmaintained since v0.2.26:\n%s", msg)
	}
}

func TestProviderErrorMessage_OllamaSaysPull(t *testing.T) {
	pe := &ProviderError{Provider: "ollama", Model: "qwen9:1b", Kind: KindModelNotFound}
	if msg := pe.Error(); !strings.Contains(msg, "ollama pull qwen9:1b") {
		t.Errorf("ollama remediation should be a pull command:\n%s", msg)
	}
}

func TestProviderErrorMessage_BedrockSaysInferenceProfile(t *testing.T) {
	pe := &ProviderError{
		Provider: "bedrock",
		Model:    "anthropic.claude-haiku-4-5-20251001-v1:0",
		Kind:     KindModelNotFound,
	}
	msg := pe.Error()
	if !strings.Contains(msg, "us.anthropic.claude-haiku-4-5-20251001-v1:0") {
		t.Errorf("bedrock remediation should show the inference-profile form:\n%s", msg)
	}
}

// A long provider payload must not push the remediation off screen.
func TestProviderErrorMessage_DetailIsBounded(t *testing.T) {
	pe := &ProviderError{Provider: "openai", Kind: KindServer, Detail: strings.Repeat("x", 5000)}
	if len(pe.Error()) > 800 {
		t.Errorf("message should stay bounded, got %d bytes", len(pe.Error()))
	}
}

func TestIsModelNotFound(t *testing.T) {
	dead := &ProviderError{Provider: "openai", Kind: KindModelNotFound}
	if !IsModelNotFound(dead) {
		t.Error("should detect a model_not_found error")
	}
	// Must survive wrapping — the QA pipeline sees these several
	// fmt.Errorf layers up.
	if !IsModelNotFound(wrap(wrap(dead))) {
		t.Error("should detect through wrapping")
	}
	if IsModelNotFound(&ProviderError{Kind: KindRateLimit}) {
		t.Error("rate limit is not a model problem")
	}
	if IsModelNotFound(nil) {
		t.Error("nil is not a model problem")
	}
}

func TestRankAlternatives(t *testing.T) {
	live := []string{
		"gpt-4o-mini", "gpt-5.6-sol", "gpt-5.6-luna", "gpt-5.6-luna-2026-04-11",
		"text-embedding-3-small", "gpt-5.6-terra",
	}
	got := rankAlternatives("gpt-5.3-chat-latest", live, 3, "")
	if len(got) != 3 {
		t.Fatalf("want 3 suggestions, got %v", got)
	}
	for _, g := range got {
		if !strings.HasPrefix(g, "gpt-5.") {
			t.Errorf("suggestions should favor the same family, got %v", got)
		}
	}
	// Unpinned alias before its dated snapshot: shorter wins the tie.
	luna, snapshot := indexOf(got, "gpt-5.6-luna"), indexOf(got, "gpt-5.6-luna-2026-04-11")
	if luna >= 0 && snapshot >= 0 && luna > snapshot {
		t.Errorf("unpinned alias should rank above its dated snapshot: %v", got)
	}
}

// End-to-end through the real HTTP client: a retired-model 404 must fail
// on the first attempt (not burn the retry ladder) and arrive as a
// classified, actionable error.
func TestOpenAILLM_RetiredModelFailsFastWithGuidance(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "gpt-5.3-chat-latest")

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			// The suggestion probe: answer it so the error can name
			// live models the way it would in production.
			_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-5.6-sol"}]}`))
			return
		}
		hits++
		w.WriteHeader(404)
		_, _ = w.Write([]byte(`{"error":{"message":"The model ` + "`gpt-5.3-chat-latest`" + ` does not exist","code":"model_not_found"}}`))
	}))
	defer srv.Close()

	o, err := NewOpenAILLM("gpt-5.3-chat-latest", srv.URL, "sk-test", 100)
	if err != nil {
		t.Fatal(err)
	}
	o.Role = RoleQA
	o.MaxRetries = 6

	_, callErr := o.Generate("q")
	if callErr == nil {
		t.Fatal("expected an error for a retired model")
	}
	if hits != 1 {
		t.Errorf("a dead model must not be retried; saw %d attempts", hits)
	}
	if !IsModelNotFound(callErr) {
		t.Fatalf("want KindModelNotFound, got %v", callErr)
	}
	msg := callErr.Error()
	for _, want := range []string{"SHMEM_QA_MODEL", "gpt-5.6-luna"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
}

// A transport-level failure is retryable and must not be mislabeled as a
// config problem — otherwise a flaky network sends users editing a
// perfectly good model name.
func TestOpenAILLM_NetworkFailureIsNotAModelProblem(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close() // nothing listening

	o, _ := NewOpenAILLM("gpt-4o-mini", srv.URL, "sk-test", 100)
	o.MaxRetries = 1
	_, err := o.Generate("q")
	if err == nil {
		t.Fatal("expected an error")
	}
	if IsModelNotFound(err) {
		t.Errorf("network failure must not be classified as a dead model: %v", err)
	}
	if pe := AsProviderError(err); pe == nil || pe.Kind != KindNetwork {
		t.Errorf("want KindNetwork, got %v", err)
	}
}

func wrap(err error) error { return &wrapped{err} }

type wrapped struct{ err error }

func (w *wrapped) Error() string { return "wrapped: " + w.err.Error() }
func (w *wrapped) Unwrap() error { return w.err }

func indexOf(hay []string, needle string) int {
	for i, h := range hay {
		if h == needle {
			return i
		}
	}
	return -1
}

// shmem's own default for the role is hoisted to the front of the
// suggestions. Pure similarity ranking picks badly here: against
// OpenAI's real catalog, the models lexically closest to the retired
// gpt-5.3-chat-latest are gpt-5.1 / gpt-5.2 / gpt-5.3-codex — older
// generations and a coding-specific model. The validated default belongs
// first, and it keeps the suggestion list consistent with the "unset it
// to use shmem's default" line right above it.
func TestRankAlternatives_PrefersShmemDefault(t *testing.T) {
	live := []string{"gpt-5.1", "gpt-5.2", "gpt-5.3-codex", "gpt-5.6-terra", "gpt-5.6-luna"}

	got := rankAlternatives("gpt-5.3-chat-latest", live, 4, "gpt-5.6-terra")
	if len(got) == 0 || got[0] != "gpt-5.6-terra" {
		t.Fatalf("shmem's default should lead: %v", got)
	}
	// And it must not appear twice.
	if indexOf(got[1:], "gpt-5.6-terra") >= 0 {
		t.Errorf("preferred model duplicated: %v", got)
	}
	if len(got) != 4 {
		t.Errorf("limit should still hold, got %d: %v", len(got), got)
	}

	// A preferred model the provider doesn't serve must not be invented
	// into the list — that would be recommending a model we just failed
	// to find.
	got = rankAlternatives("gpt-5.3-chat-latest", live, 3, "gpt-9.9-unicorn")
	if indexOf(got, "gpt-9.9-unicorn") >= 0 {
		t.Errorf("must not suggest a model absent from the live list: %v", got)
	}
}

// A deprecated-parameter 400 must not render as a dead model. The whole
// point of classifying it apart is the text the user actually reads: the
// old diagnosis led with "no such model" and offered replacements, which
// sends someone to change a setting that was never wrong. The model id is
// live and correctly configured, and the remediation has to say so.
func TestProviderError_DeprecatedParamDoesNotReadAsDeadModel(t *testing.T) {
	detail := "`temperature` is deprecated for this model."
	pe := &ProviderError{
		Provider: "anthropic",
		Model:    "claude-haiku-5-5",
		Kind:     classifyHTTP(400, `{"error":{"message":"`+detail+`"}}`),
		Status:   400,
		Detail:   detail,
	}
	if pe.Kind != KindBadRequest {
		t.Fatalf("Kind = %q, want %q", pe.Kind, KindBadRequest)
	}

	got := pe.Error()
	for _, unwanted := range []string{"no such model", "has been retired", "no access to it"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("Error() contains %q — reads as a dead model:\n%s", unwanted, got)
		}
	}
	if !strings.Contains(got, "shmem bug") {
		t.Errorf("Error() does not name this as a shmem bug:\n%s", got)
	}
	if !strings.Contains(got, "claude-haiku-5-5") {
		t.Errorf("Error() omits the model id:\n%s", got)
	}
}
