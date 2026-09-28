package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// setupOpenAIProbe points the openai provider at a local server and
// gives it a key, so checkModelHealth exercises the real code path
// without touching the network.
func setupOpenAIProbe(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "sk-test")
	t.Setenv("SHMEM_OPENAI_API_KEY", "")
}

func modelList(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/models") {
			w.WriteHeader(404)
			return
		}
		_, _ = w.Write([]byte(body))
	}
}

func TestCheckModelHealth_LiveModelIsOK(t *testing.T) {
	setupOpenAIProbe(t, modelList(`{"data":[{"id":"gpt-4o-mini"}]}`))

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-4o-mini")
	if h.Status != "ok" {
		t.Errorf("want ok, got %q (%s)", h.Status, h.Summary)
	}
}

// The whole point: a retired model must read as broken, with the fix
// attached — not as "API key configured".
func TestCheckModelHealth_RetiredModelIsDeadWithAdvice(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "gpt-5.3-chat-latest")
	setupOpenAIProbe(t, modelList(`{"data":[{"id":"gpt-5.6-luna"},{"id":"gpt-4o-mini"}]}`))

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-5.3-chat-latest")
	if h.Status != "dead" {
		t.Fatalf("want dead, got %q (%s)", h.Status, h.Summary)
	}
	if !strings.Contains(h.Summary, "reads will fail") {
		t.Errorf("summary should say reads break: %q", h.Summary)
	}
	for _, want := range []string{"SHMEM_QA_MODEL", "~/.shmem/.env", "gpt-5.6-luna"} {
		if !strings.Contains(h.Advice, want) {
			t.Errorf("advice missing %q:\n%s", want, h.Advice)
		}
	}
}

// An unreachable provider is "unverified", never "dead". Reporting a
// network blip as a dead model sends users to edit working config —
// worse than saying nothing.
func TestCheckModelHealth_UnreachableIsUnverified(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	srv.Close()
	t.Setenv("SHMEM_OPENAI_BASE_URL", srv.URL)
	t.Setenv("OPENAI_API_KEY", "sk-test")

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-4o-mini")
	if h.Status != "unverified" {
		t.Errorf("want unverified, got %q (%s)", h.Status, h.Summary)
	}
	if h.Advice != "" {
		t.Errorf("unverified must not carry dead-model remediation: %q", h.Advice)
	}
}

func TestCheckModelHealth_MissingKeyIsUnverifiedWithHint(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("SHMEM_OPENAI_API_KEY", "")

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-4o-mini")
	if h.Status != "unverified" {
		t.Errorf("want unverified, got %q", h.Status)
	}
	if !strings.Contains(h.Summary, "OPENAI_API_KEY") {
		t.Errorf("should name the env var to set: %q", h.Summary)
	}
}

// Providers we can't enumerate are "skipped" — distinct from both "ok"
// and "dead", because claiming either would be a lie.
func TestCheckModelHealth_UnlistableProvidersAreSkipped(t *testing.T) {
	for _, p := range []string{"bedrock", "mock"} {
		h := checkModelHealth(llm.RoleQA, p, "whatever")
		if h.Status != "skipped" {
			t.Errorf("%s: want skipped, got %q (%s)", p, h.Status, h.Summary)
		}
	}
}

func TestResolveQAProviderModel_FallbackChain(t *testing.T) {
	cases := []struct {
		name                  string
		env                   map[string]string
		wantProvider, wantMdl string
	}{
		{
			name:         "explicit QA vars win",
			env:          map[string]string{"SHMEM_QA_PROVIDER": "openai", "SHMEM_QA_MODEL": "gpt-4o-mini", "SHMEM_LLM_PROVIDER": "anthropic", "SHMEM_LLM_MODEL": "claude-x"},
			wantProvider: "openai", wantMdl: "gpt-4o-mini",
		},
		{
			// The shape of the reported incident: only the routing vars
			// are set, and QA inherits them.
			name:         "QA inherits the routing vars",
			env:          map[string]string{"SHMEM_LLM_PROVIDER": "openai", "SHMEM_LLM_MODEL": "gpt-4.1-nano"},
			wantProvider: "openai", wantMdl: "gpt-4.1-nano",
		},
		{
			name:         "unpinned model resolves to shmem's default",
			env:          map[string]string{"SHMEM_QA_PROVIDER": "openai"},
			wantProvider: "openai", wantMdl: llm.DefaultOpenAIModel,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, k := range []string{"SHMEM_QA_PROVIDER", "SHMEM_QA_MODEL", "SHMEM_LLM_PROVIDER", "SHMEM_LLM_MODEL"} {
				t.Setenv(k, tc.env[k])
			}
			gotP, gotM := resolveQAProviderModel()
			if gotP != tc.wantProvider || gotM != tc.wantMdl {
				t.Errorf("got (%s, %s), want (%s, %s)", gotP, gotM, tc.wantProvider, tc.wantMdl)
			}
		})
	}
}

// A model the provider still lists but has already retired is the exact
// shape of the reported incident (OpenAI keeps retired models in
// /v1/models with a past shutdown_date). It must demote to "dead" —
// otherwise `admin status` prints a green line over a broken read path,
// which is the bug this command was fixed to stop doing.
func TestCheckModelHealth_RetiredButListedIsDead(t *testing.T) {
	t.Setenv("SHMEM_QA_MODEL", "gpt-5.3-chat-latest")
	setupOpenAIProbe(t, modelList(`{"data":[
		{"id":"gpt-5.3-chat-latest","shutdown_date":"2026-08-10"},
		{"id":"gpt-5.6-terra"}
	]}`))

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-5.3-chat-latest")
	if !h.Broken() {
		t.Fatalf("want dead, got %q (%s)", h.Status, h.Summary)
	}
	if !strings.Contains(h.Advice, "2026-08-10") {
		t.Errorf("advice should name the retirement date:\n%s", h.Advice)
	}
}

// Works today, dies on a published date: warn, don't fail. This is the
// window where the fix is cheap, and it's the state the reporting user
// was in for weeks before anything broke.
func TestCheckModelHealth_ExpiringWarnsWithoutBreaking(t *testing.T) {
	setupOpenAIProbe(t, modelList(`{"data":[{"id":"gpt-4.1-nano","shutdown_date":"2099-10-23"}]}`))

	h := checkModelHealth(llm.RoleQA, "openai", "gpt-4.1-nano")
	if h.Status != "expiring" {
		t.Fatalf("want expiring, got %q (%s)", h.Status, h.Summary)
	}
	if h.Broken() {
		t.Error("an expiring model still works — must not be reported broken")
	}
	if !strings.Contains(h.Summary, "2099-10-23") {
		t.Errorf("summary should name the date: %q", h.Summary)
	}
}
