package llm

import (
	"context"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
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
// in the same family as shmem's default that nobody has benchmarked, or
// when the default itself no longer answers. It runs on a schedule in CI so a
// stale default shows up as a failing job; locally:
//
//	SHMEM_MODEL_FRESHNESS=1 ANTHROPIC_API_KEY=... go test -tags sqlite_fts5 -run TestDefaultModelsAreCurrent ./internal/llm/
func notYetBenchmarked(def string, newer []string) []string {
	var out []string
	for _, id := range newer {
		if !slices.Contains(benchmarkedNotAdopted[def], id) {
			out = append(out, id)
		}
	}
	return out
}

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
			if newer := notYetBenchmarked(def, NewerInFamily(def, served)); len(newer) > 0 {
				t.Errorf("%s default %q is behind: the provider serves %v. Benchmark it, then bump the default or add it to benchmarkedNotAdopted (internal/llm/models.go).", c.provider, def, newer)
			}
			// A provider can stop serving a model while still listing it
			// (Gemini withdrew gemini-2.5-flash from new keys that way), so
			// make one tiny call to the default itself.
			l, err := NewLLM(ProviderConfig{Provider: c.provider, Model: def, MaxTokens: 256})
			if err != nil {
				t.Fatalf("create %s client for %q: %v", c.provider, def, err)
			}
			if _, err := l.Generate("Reply with the word OK."); err != nil {
				t.Errorf("%s default %q does not answer: %v", c.provider, def, err)
			}
		})
	}
	// ListModels has no Vertex catalog, so for Claude on Vertex the check is
	// the call alone. It goes without the fallback, so a default Vertex
	// refuses fails here instead of quietly answering on Haiku 4.5.
	t.Run("vertex/claude", func(t *testing.T) {
		if firstNonEmpty(os.Getenv("SHMEM_VERTEX_PROJECT"), os.Getenv("GOOGLE_CLOUD_PROJECT")) == "" {
			t.Skip("no GCP project in the environment (SHMEM_VERTEX_PROJECT, with Application Default Credentials)")
		}
		checked++
		l, err := NewVertexLLM(VertexClaudeModel, 256, "", "")
		if err != nil {
			t.Fatalf("create vertex client for %q: %v", defaultVertexClaudeModel, err)
		}
		a := l.(*AnthropicLLM)
		a.fallbackModel = ""
		if _, err := a.Generate("Reply with the word OK."); err != nil {
			t.Errorf("vertex default %q does not answer: %v", defaultVertexClaudeModel, err)
		}
	})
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

// TestClaudeDefaultsMatchAnthropic keeps the Claude defaults on Bedrock and
// Vertex on the model DefaultAnthropicModel names, and their fallbacks on one
// model. TestDefaultModelsAreCurrent reads a newer Claude from the Anthropic
// API's catalog, so this is what makes bumping that default carry over.
func TestClaudeDefaultsMatchAnthropic(t *testing.T) {
	want, ok := claudeModelVersion(DefaultAnthropicModel)
	if !ok {
		t.Fatalf("can't read a Claude version from DefaultAnthropicModel %q", DefaultAnthropicModel)
	}
	wantFallback, ok := claudeModelVersion(fallbackVertexClaudeModel)
	if !ok {
		t.Fatalf("can't read a Claude version from fallbackVertexClaudeModel %q", fallbackVertexClaudeModel)
	}
	defaults := []string{defaultVertexClaudeModel}
	fallbacks := []string{}
	for _, region := range []string{"us-east-1", "eu-west-1", "ap-northeast-1", "ap-southeast-2", "sa-east-1"} {
		defaults = append(defaults, defaultBedrockModel(region))
		fallbacks = append(fallbacks, fallbackBedrockModel(region))
	}
	for _, id := range defaults {
		if got, ok := claudeModelVersion(id); !ok || got != want {
			t.Errorf("default %q is not %s, the Anthropic default", id, DefaultAnthropicModel)
		}
	}
	for _, id := range fallbacks {
		if got, ok := claudeModelVersion(id); !ok || got != wantFallback {
			t.Errorf("fallback %q is not the model Vertex falls back to, %s", id, fallbackVertexClaudeModel)
		}
	}
}

// bedrockIDVersion is the API version Bedrock appends to a model id.
var bedrockIDVersion = regexp.MustCompile(`-v\d+:\d+$`)

// claudeModelVersion reads the Claude model out of a Bedrock or Vertex id,
// such as "us.anthropic.claude-haiku-5-5" or "claude-haiku-4-5@20251001".
func claudeModelVersion(id string) (modelVersion, bool) {
	if i := strings.Index(id, "claude-"); i >= 0 {
		id = id[i:]
	}
	id, _, _ = strings.Cut(id, "@")
	return parseModelVersion(bedrockIDVersion.ReplaceAllString(id, ""))
}
