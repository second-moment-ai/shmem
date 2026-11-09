package llm

import (
	"context"
	"os"
	"reflect"
	"testing"
	"time"
)

func TestNewerInFamily(t *testing.T) {
	cases := []struct {
		name   string
		model  string
		served []string
		want   []string
	}{
		{
			name:   "anthropic newer minor in the same tier",
			model:  "claude-haiku-4-5-20251001",
			served: []string{"claude-haiku-4-5-20251001", "claude-haiku-5-5", "claude-sonnet-6", "claude-opus-4-1"},
			want:   []string{"claude-haiku-5-5"},
		},
		{
			name:   "anthropic bare major counts as minor zero",
			model:  "claude-haiku-5",
			served: []string{"claude-haiku-5", "claude-haiku-5-1", "claude-haiku-4-9"},
			want:   []string{"claude-haiku-5-1"},
		},
		{
			name:   "anthropic dated snapshot of the same version is not newer",
			model:  "claude-haiku-5-5",
			served: []string{"claude-haiku-5-5", "claude-haiku-5-5-20270101", "claude-sonnet-7"},
			want:   nil,
		},
		{
			name:   "gemini compares within the exact tier",
			model:  "gemini-2.5-flash",
			served: []string{"gemini-2.5-flash", "gemini-3.0-flash", "gemini-3.0-flash-lite", "gemini-3.5-pro", "gemini-3.5-flash-preview-0901"},
			want:   []string{"gemini-3.0-flash"},
		},
		{
			name:   "openrouter keeps the vendor prefix",
			model:  "google/gemini-2.5-flash",
			served: []string{"google/gemini-3.0-flash", "acme/gemini-9.0-flash", "gemini-4.0-flash"},
			want:   []string{"google/gemini-3.0-flash"},
		},
		{
			name:   "openai compares within the tier name",
			model:  "gpt-5.6-terra",
			served: []string{"gpt-5.6-terra", "gpt-5.7-terra", "gpt-5.7-luna", "gpt-6-terra", "gpt-5.7-terra-2027-01-01"},
			want:   []string{"gpt-5.7-terra", "gpt-6-terra"},
		},
		{
			name:   "an unrecognized default is never flagged",
			model:  "qwen2.5:1.5b",
			served: []string{"qwen3:1.5b", "qwen2.5:7b"},
			want:   nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := NewerInFamily(tc.model, tc.served)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("NewerInFamily(%q) = %v, want %v", tc.model, got, tc.want)
			}
		})
	}
}

// TestDefaultModelsAreCurrent asks each provider with a key in the
// environment for its live catalog and fails when it serves a newer model
// in the same family as shmem's default. It runs on a schedule in CI so a
// stale default shows up as a failing job; locally:
//
//	SHMEM_MODEL_FRESHNESS=1 ANTHROPIC_API_KEY=... go test -tags sqlite_fts5 -run TestDefaultModelsAreCurrent ./internal/llm/
func TestDefaultModelsAreCurrent(t *testing.T) {
	if os.Getenv("SHMEM_MODEL_FRESHNESS") == "" {
		t.Skip("set SHMEM_MODEL_FRESHNESS=1 and provider API keys (calls each provider's models endpoint)")
	}
	checks := []struct {
		provider string
		role     Role
		hasKey   bool
	}{
		{"anthropic", RoleQA, anthropicKey() != ""},
		{"openai", RoleQA, openAIKey() != ""},
		{"openai", RoleRouting, openAIKey() != ""},
		{"gemini", RoleQA, geminiKey() != ""},
		{"openrouter", RoleQA, openRouterKey() != ""},
	}
	checked := 0
	for _, c := range checks {
		def := DefaultModelForRole(c.provider, c.role)
		t.Run(c.provider+"/"+string(c.role), func(t *testing.T) {
			if !c.hasKey {
				t.Skipf("no %s API key in the environment", c.provider)
			}
			checked++
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			served, err := ListModels(ctx, ProviderConfig{Provider: c.provider})
			if err != nil {
				t.Fatalf("list %s models: %v", c.provider, err)
			}
			if newer := NewerInFamily(def, served); len(newer) > 0 {
				t.Errorf("%s default %q is behind: the provider serves %v. Bump it in internal/llm/models.go after a benchmark run (see the bump policy there).", c.provider, def, newer)
			}
		})
	}
	if checked == 0 {
		// The scheduled run sets SHMEM_MODEL_FRESHNESS_STRICT, since a check
		// that checks nothing must not look green there. Pull-request runs
		// don't: Dependabot and fork runs get no secrets.
		if os.Getenv("SHMEM_MODEL_FRESHNESS_STRICT") != "" {
			t.Fatal("SHMEM_MODEL_FRESHNESS_STRICT is set but no provider API key is, so nothing was checked")
		}
		t.Skip("no provider API key in the environment, so nothing was checked")
	}
}
