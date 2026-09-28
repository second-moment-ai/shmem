package llm

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestListModels_OpenAIShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-test" {
			t.Errorf("missing bearer auth, got %q", got)
		}
		_, _ = w.Write([]byte(`{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-4o-mini"},{"id":""}]}`))
	}))
	defer srv.Close()

	got, err := ListModels(context.Background(), ProviderConfig{
		Provider: "openai", BaseURL: srv.URL, APIKey: "sk-test",
	})
	if err != nil {
		t.Fatal(err)
	}
	// Empty ids are dropped so they can't be "suggested" back at a user.
	if len(got) != 2 || got[0] != "gpt-5.6-luna" {
		t.Errorf("got %v", got)
	}
}

func TestListModels_OllamaShape(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/tags" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"models":[{"name":"qwen2.5:1.5b","model":"qwen2.5:1.5b"}]}`))
	}))
	defer srv.Close()

	got, err := ListModels(context.Background(), ProviderConfig{Provider: "ollama", BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "qwen2.5:1.5b" {
		t.Errorf("got %v", got)
	}
}

func TestListModels_UnsupportedProviders(t *testing.T) {
	for _, p := range []string{"bedrock", "mock"} {
		_, err := ListModels(context.Background(), ProviderConfig{Provider: p})
		if !errors.Is(err, ErrListNotSupported) {
			t.Errorf("%s: want ErrListNotSupported, got %v", p, err)
		}
	}
}

// VerifyModel is what makes `shmem admin status` able to say "your model
// is dead" instead of "API key configured".
func TestVerifyModel_LiveModelPasses(t *testing.T) {
	srv := newModelListServer(t, `{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-4o-mini"}]}`)
	defer srv.Close()

	if _, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, APIKey: "sk-test",
	}); err != nil {
		t.Errorf("a served model should verify clean, got %v", err)
	}
}

func TestVerifyModel_DeadModelReportsAlternatives(t *testing.T) {
	srv := newModelListServer(t, `{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-5.6-sol"},{"id":"gpt-4o-mini"}]}`)
	defer srv.Close()

	_, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-5.3-chat-latest", Role: RoleQA, BaseURL: srv.URL, APIKey: "sk-test",
	})
	if !IsModelNotFound(err) {
		t.Fatalf("want KindModelNotFound, got %v", err)
	}
	pe := AsProviderError(err)
	if len(pe.Alt) == 0 {
		t.Fatal("want ranked alternatives")
	}
	if !strings.HasPrefix(pe.Alt[0], "gpt-5.") {
		t.Errorf("closest family should rank first, got %v", pe.Alt)
	}
}

// An unreachable provider must be reported as "couldn't verify", never
// as "your model is dead" — a false accusation sends users editing
// working config.
func TestVerifyModel_UnreachableIsNotAVerdict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()

	_, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, APIKey: "sk-test",
	})
	if err == nil {
		t.Fatal("expected an error")
	}
	if IsModelNotFound(err) {
		t.Errorf("unreachable must not be reported as a dead model: %v", err)
	}
}

// A provider that answers the list request with an error (bad key, for
// instance) is also not a verdict on the model.
func TestVerifyModel_ListErrorIsNotAVerdict(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided"}}`))
	}))
	defer srv.Close()

	_, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-4o-mini", BaseURL: srv.URL, APIKey: "sk-bad",
	})
	if err == nil || IsModelNotFound(err) {
		t.Errorf("want a non-verdict error, got %v", err)
	}
}

// With no model pinned, verification must check shmem's own default —
// that's the case where a stale shipped default gets caught.
func TestVerifyModel_EmptyModelChecksTheDefault(t *testing.T) {
	srv := newModelListServer(t, `{"data":[{"id":"some-other-model"}]}`)
	defer srv.Close()

	_, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "", BaseURL: srv.URL, APIKey: "sk-test",
	})
	pe := AsProviderError(err)
	if pe == nil || pe.Model != DefaultOpenAIModel {
		t.Errorf("want the default model named in the verdict, got %v", err)
	}
}

func TestModelNamesMatch(t *testing.T) {
	cases := []struct {
		live, want string
		match      bool
	}{
		{"qwen2.5:1.5b", "qwen2.5:1.5b", true},
		// ollama's implicit :latest on either side
		{"llama3:latest", "llama3", true},
		{"llama3", "llama3:latest", true},
		// bedrock inference-profile prefixes vs first-party ids
		{"claude-haiku-4-5-20251001", "us.claude-haiku-4-5-20251001", true},
		{"gpt-4o-mini", "gpt-4o", false},
		{"GPT-4O-MINI", "gpt-4o-mini", true},
	}
	for _, tc := range cases {
		if got := modelNamesMatch(tc.live, tc.want); got != tc.match {
			t.Errorf("modelNamesMatch(%q, %q) = %v, want %v", tc.live, tc.want, got, tc.match)
		}
	}
}

// SHMEM_NO_MODEL_PROBE must fully suppress the network lookup — offline
// environments and hermetic tests depend on it.
func TestSuggestAlternatives_KillSwitch(t *testing.T) {
	t.Setenv("SHMEM_NO_MODEL_PROBE", "1")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("probe should not have been attempted")
	}))
	defer srv.Close()

	if got := suggestAlternatives(providerIdentity{
		provider: "openai", model: "dead", baseURL: srv.URL, apiKey: "sk-test",
	}); got != nil {
		t.Errorf("want no suggestions, got %v", got)
	}
}

func newModelListServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/models" {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(body))
	}))
}

// The bug this whole package exists to catch, in the one shape that
// almost slipped through: OpenAI keeps retired models in /v1/models with
// a past shutdown_date, so "present in the catalog" does NOT mean
// "invokable". Verified live 2026-08-24 — gpt-5.3-chat-latest was listed,
// carried shutdown_date 2026-08-10, and 404'd on chat/completions.
//
// A membership-only check reports this model healthy, which is the
// original "status says OK when the model is dead" bug reproduced one
// layer down.
func TestVerifyModel_RetiredButStillListedIsDead(t *testing.T) {
	srv := newModelListServer(t, `{"data":[
		{"id":"gpt-5.3-chat-latest","shutdown_date":"2026-08-10"},
		{"id":"gpt-5.6-terra","shutdown_date":null},
		{"id":"gpt-5.6-luna"}
	]}`)
	defer srv.Close()

	info, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-5.3-chat-latest", Role: RoleQA,
		BaseURL: srv.URL, APIKey: "sk-test",
	})
	if !IsModelNotFound(err) {
		t.Fatalf("a retired-but-listed model must be reported dead, got %v", err)
	}
	if info.ShutdownDate.Format("2006-01-02") != "2026-08-10" {
		t.Errorf("shutdown date should be surfaced, got %v", info.ShutdownDate)
	}
	pe := AsProviderError(err)
	if !strings.Contains(pe.Detail, "2026-08-10") {
		t.Errorf("detail should name the retirement date: %q", pe.Detail)
	}
	// And the suggested replacements must not include the dead model.
	for _, a := range pe.Alt {
		if a == "gpt-5.3-chat-latest" {
			t.Errorf("must not suggest the retired model back: %v", pe.Alt)
		}
	}
}

// A model with a shutdown date still in the future works today. It must
// verify clean (reads aren't broken) while still reporting the date, so
// callers can warn instead of failing.
func TestVerifyModel_FutureShutdownIsOKButFlagged(t *testing.T) {
	srv := newModelListServer(t, `{"data":[{"id":"gpt-4.1-nano","shutdown_date":"2099-10-23"}]}`)
	defer srv.Close()

	info, err := VerifyModel(context.Background(), ProviderConfig{
		Provider: "openai", Model: "gpt-4.1-nano", BaseURL: srv.URL, APIKey: "sk-test",
	})
	if err != nil {
		t.Fatalf("a model that still works must not be reported dead: %v", err)
	}
	if !info.Expiring(time.Now()) {
		t.Errorf("should report as expiring, got %+v", info)
	}
	if info.Retired(time.Now()) {
		t.Error("a future date is not retired")
	}
}

// Suggestions prefer models with no retirement date over ones already on
// the clock — otherwise the fix for a dead model is another dying model.
func TestLiveModelNames_DeprioritizesExpiringAndDropsRetired(t *testing.T) {
	now := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	catalog := []ModelInfo{
		{ID: "retired", ShutdownDate: time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)},
		{ID: "expiring", ShutdownDate: time.Date(2026, 10, 23, 0, 0, 0, 0, time.UTC)},
		{ID: "healthy"},
	}
	got := liveModelNames(catalog, now)
	want := []string{"healthy", "expiring"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("got %v, want %v", got, want)
		}
	}
}

func TestParseShutdownDate(t *testing.T) {
	if !parseShutdownDate("").IsZero() {
		t.Error("empty should be zero")
	}
	// A provider changing its date format must not make shmem start
	// calling working models dead, so unparseable reads as "no date".
	if !parseShutdownDate("next tuesday").IsZero() {
		t.Error("unparseable should be zero (benign), not an error")
	}
	got := parseShutdownDate("2026-08-10")
	if got.Format("2006-01-02") != "2026-08-10" {
		t.Errorf("got %v", got)
	}
}

// Providers that publish no retirement dates (anthropic, gemini, ollama)
// must not be treated as "expiring soon" or "retired" — a zero date
// means "no known retirement", never "unknown, assume bad".
func TestModelInfo_NoDateIsHealthy(t *testing.T) {
	m := ModelInfo{ID: "claude-haiku-4-5-20251001"}
	now := time.Now()
	if m.Retired(now) || m.Expiring(now) {
		t.Errorf("a model with no published date must read as healthy: %+v", m)
	}
}
