package llm

import (
	"os"
	"path/filepath"
	"testing"
)

// isolateAWSRegion clears every region source so the missing-region path is
// deterministic regardless of the test machine's ~/.aws setup.
func isolateAWSRegion(t *testing.T) {
	t.Helper()
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("SHMEM_AWS_REGION", "")
	empty := filepath.Join(t.TempDir(), "none")
	t.Setenv("AWS_CONFIG_FILE", empty)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", empty)
}

func TestNewBedrockLLM_DefaultModelAndRegion(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "")
	// Default model is region-aware: current Anthropic models on Bedrock are
	// invocable only via a region-partition inference profile, so the default
	// must carry the matching prefix or invoke fails with a 400.
	cases := map[string][2]string{
		"us-east-1":      {"us.anthropic.claude-haiku-5-5", "us.anthropic.claude-haiku-4-5-20251001-v1:0"},
		"us-west-2":      {"us.anthropic.claude-haiku-5-5", "us.anthropic.claude-haiku-4-5-20251001-v1:0"},
		"eu-west-1":      {"eu.anthropic.claude-haiku-5-5", "eu.anthropic.claude-haiku-4-5-20251001-v1:0"},
		"ap-northeast-1": {"jp.anthropic.claude-haiku-5-5", "apac.anthropic.claude-haiku-4-5-20251001-v1:0"},
		"ap-southeast-2": {"au.anthropic.claude-haiku-5-5", "apac.anthropic.claude-haiku-4-5-20251001-v1:0"},
		"sa-east-1":      {"global.anthropic.claude-haiku-5-5", "us.anthropic.claude-haiku-4-5-20251001-v1:0"},
	}
	for region, models := range cases {
		want, wantFallback := models[0], models[1]
		t.Run(region, func(t *testing.T) {
			a, err := NewBedrockLLM("", 0, region)
			if err != nil {
				t.Fatalf("construct: %v", err)
			}
			if a.Model != want {
				t.Errorf("Model = %q, want %q", a.Model, want)
			}
			if a.fallbackModel != wantFallback {
				t.Errorf("fallbackModel = %q, want %q", a.fallbackModel, wantFallback)
			}
			if a.MaxTokens != 512 {
				t.Errorf("MaxTokens = %d, want 512", a.MaxTokens)
			}
			// It satisfies the LLM interface via the shared AnthropicLLM machinery.
			var _ LLM = a
		})
	}
}

func TestNewBedrockLLM_ModelOverridePreserved(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "")
	a, err := NewBedrockLLM("us.anthropic.claude-opus-4-8", 4096, "eu-west-1")
	if err != nil {
		t.Fatalf("construct: %v", err)
	}
	if a.Model != "us.anthropic.claude-opus-4-8" {
		t.Errorf("Model = %q, want the override", a.Model)
	}
	if a.fallbackModel != "" {
		t.Errorf("fallbackModel = %q; a model the user chose must not be swapped out", a.fallbackModel)
	}
	if a.MaxTokens != 4096 {
		t.Errorf("MaxTokens = %d, want 4096", a.MaxTokens)
	}
}

func TestNewBedrockLLM_RegionFromEnv(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "")
	t.Setenv("SHMEM_AWS_REGION", "ap-southeast-2")
	if _, err := NewBedrockLLM("", 0, ""); err != nil {
		t.Fatalf("SHMEM_AWS_REGION should satisfy the region requirement: %v", err)
	}
}

func TestNewBedrockLLM_MissingRegionErrors(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "")
	isolateAWSRegion(t)
	if _, err := NewBedrockLLM("", 0, ""); err == nil {
		t.Fatal("expected an error when no region is configured anywhere")
	}
}

func TestNewBedrockLLM_AuthRefreshRuns(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "refreshed")
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "touch "+marker)
	if _, err := NewBedrockLLM("", 0, "us-east-1"); err != nil {
		t.Fatalf("construct: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("SHMEM_AWS_AUTH_REFRESH command did not run (marker missing): %v", err)
	}
}

func TestNewBedrockLLM_AuthRefreshFailurePropagates(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "exit 3")
	if _, err := NewBedrockLLM("", 0, "us-east-1"); err == nil {
		t.Fatal("expected a failing SHMEM_AWS_AUTH_REFRESH command to abort construction")
	}
}

func TestAnthropicSupportsTemperature_BedrockPrefixes(t *testing.T) {
	cases := map[string]bool{
		"claude-haiku-4-5-20251001":             true,
		"claude-opus-4-7":                       false,
		"anthropic.claude-haiku-4-5":            true,
		"anthropic.claude-opus-4-7":             false,
		"us.anthropic.claude-opus-4-7":          false,
		"eu.anthropic.claude-opus-4-7-20260101": false,
		"us.anthropic.claude-haiku-4-5":         true,
		// Fable/Mythos have thinking always on, same class as opus-4-7's
		// extended-thinking deny-list entry.
		"claude-fable-5":               false,
		"claude-mythos-5":              false,
		"anthropic.claude-fable-5":     false,
		"us.anthropic.claude-mythos-5": false,
		// opus-4-8/sonnet-5 aren't extended-thinking models but 400 the same
		// way — confirmed live, "`temperature` is deprecated for this model".
		"claude-opus-4-8":              false,
		"claude-sonnet-5":              false,
		"eu.anthropic.claude-sonnet-5": false,
		// opus-5 and fable-5-1 (2026-09-14). fable-5-1 has no deny-list entry
		// of its own — the "claude-fable-5" prefix covers it, and this case
		// exists to catch a future edit that narrows that prefix to an exact
		// match.
		"claude-opus-5":              false,
		"us.anthropic.claude-opus-5": false,
		"claude-fable-5-1":           false,
		// haiku-5 (2026-10-15). The 5.5 refresh was nearly covered for
		// free — opus-5-5 and sonnet-5-5 prefix-match the entries above —
		// but haiku had no 5-series entry, making haiku-5-5 the one
		// current model still sending the field and 400ing on every call.
		"claude-haiku-5-5":                     false,
		"claude-haiku-5-5-20260401":            false,
		"anthropic.claude-haiku-5-5":           false,
		"us.anthropic.claude-haiku-5-5-v1:0":   false,
		"eu.anthropic.claude-haiku-5-5-v1:0":   false,
		"apac.anthropic.claude-haiku-5-5-v1:0": false,
		// The haiku-5 prefix must not swallow the 4.5 line, which still
		// accepts temperature and is shmem's default model.
		"claude-haiku-4-5": true,
	}
	for model, want := range cases {
		if got := anthropicSupportsTemperature(model); got != want {
			t.Errorf("anthropicSupportsTemperature(%q) = %v, want %v", model, got, want)
		}
	}
}

func TestRegistry_BedrockProvider(t *testing.T) {
	t.Setenv("SHMEM_AWS_AUTH_REFRESH", "")
	t.Setenv("AWS_REGION", "us-east-1")
	l, err := NewLLM(ProviderConfig{Provider: "bedrock", Model: "anthropic.claude-haiku-4-5"})
	if err != nil {
		t.Fatalf("NewLLM(bedrock): %v", err)
	}
	if l == nil {
		t.Fatal("NewLLM(bedrock) returned nil LLM")
	}
}
