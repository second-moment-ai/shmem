package llm

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/warn"
)

// clearEmbedEnv unsets every variable embedding resolution reads.
func clearEmbedEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"SHMEM_EMBED_MODEL", "SHMEM_EMBED_PROVIDER", "SHMEM_EMBED_DOWNLOAD",
		"SHMEM_QA_PROVIDER", "SHMEM_LLM_PROVIDER", "SHMEM_PROVIDER",
		"OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
	} {
		t.Setenv(k, "")
	}
	t.Setenv("GO_POTION_HOME", t.TempDir())
	// A process that downloads missing models (the CLI, a stdio server);
	// tests of one that doesn't unregister it.
	SetModelFetcher(func(string) {})
	t.Cleanup(func() { SetModelFetcher(nil) })
}

// Every case where a setting the user chose can't apply grades as a
// warning; off by choice and the default model still downloading do not.
func TestEmbedHealth(t *testing.T) {
	cases := []struct {
		name    string
		env     map[string]string
		level   EmbedLevel
		problem string // substring of Problem
	}{
		{"off by choice is a note", map[string]string{"SHMEM_EMBED_MODEL": "off"}, EmbedNote, "SHMEM_EMBED_MODEL=off"},
		{"provider with no model", map[string]string{"SHMEM_EMBED_PROVIDER": "ollama"}, EmbedWarn, "has no default model"},
		{"misspelled POTION name", map[string]string{"SHMEM_EMBED_MODEL": "potion-retrieval-64M"}, EmbedWarn, "not a POTION model"},
		{"provider with no embeddings API", map[string]string{"SHMEM_EMBED_MODEL": "some-model", "SHMEM_EMBED_PROVIDER": "anthropic"}, EmbedWarn, "no embeddings API"},
		{"inferred provider with no embeddings API names the source", map[string]string{"SHMEM_EMBED_MODEL": "some-model", "SHMEM_QA_PROVIDER": "gemini"}, EmbedWarn, "came from SHMEM_QA_PROVIDER"},
		{"openai with no key", map[string]string{"SHMEM_EMBED_MODEL": "text-embedding-3-small", "SHMEM_EMBED_PROVIDER": "openai"}, EmbedWarn, "API"},
		{"configured POTION model with downloads off", map[string]string{"SHMEM_EMBED_MODEL": "potion-base-8m", "SHMEM_EMBED_DOWNLOAD": "off"}, EmbedWarn, "SHMEM_EMBED_DOWNLOAD"},
		{"configured POTION model still arriving is a note", map[string]string{"SHMEM_EMBED_MODEL": "potion-base-8m"}, EmbedNote, "downloading"},
		{"ollama with a model is ok until a call fails", map[string]string{"SHMEM_EMBED_MODEL": "nomic-embed-text", "SHMEM_EMBED_PROVIDER": "ollama"}, EmbedOK, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resetEmbedderCache(t)
			clearEmbedEnv(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			h := EmbedHealthFromEnv()
			if h.Level != tc.level {
				t.Fatalf("level = %v, want %v (%+v)", h.Level, tc.level, h)
			}
			if !strings.Contains(h.Problem, tc.problem) {
				t.Errorf("problem = %q, want it to contain %q", h.Problem, tc.problem)
			}
			if tc.level == EmbedWarn && !strings.Contains(h.Message(), KeywordOnly) {
				t.Errorf("warning %q does not say recall is keyword-only", h.Message())
			}
		})
	}
}

// The default model (off under go test, so built by hand here) arriving in
// the background is a note; with downloads off it can never arrive, so
// it warns.
func TestEmbedHealthDefaultModel(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	cfg := EmbedConfig{Provider: DefaultEmbedProvider, Model: DefaultPotionModel, Default: true}
	if h := embedHealth(cfg, time.Now()); h.Level != EmbedNote || !strings.Contains(h.Label, "default") {
		t.Fatalf("default model downloading: %+v, want a note", h)
	}
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	if h := embedHealth(cfg, time.Now()); h.Level != EmbedWarn {
		t.Fatalf("default model with downloads off: %+v, want a warning", h)
	}
}

// An HTTP server registers no fetcher for the default model, so nothing
// downloads it: the note must not say it is downloading.
func TestEmbedHealthDefaultModelNoFetcher(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	SetModelFetcher(nil)
	cfg := EmbedConfig{Provider: DefaultEmbedProvider, Model: DefaultPotionModel, Default: true}
	h := embedHealth(cfg, time.Now())
	if h.Level != EmbedNote || strings.Contains(h.Problem, "downloading") || !strings.Contains(h.Fix, "shmem admin embed") {
		t.Fatalf("default model with no fetcher: %+v, want a note pointing at shmem admin embed", h)
	}
}

// The default model being fetched is the only "not ready" that may stay
// quiet: a configured model whose download had time to finish warns.
func TestEmbedHealthConfiguredModelDownloadStalled(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "potion-base-8m")
	dir := os.Getenv("GO_POTION_HOME")
	stamp := filepath.Join(dir, "BASE8M.fetch-attempt")
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := EmbedConfigFromEnv()
	now := time.Now()
	if h := embedHealth(cfg, now); h.Level != EmbedNote {
		t.Fatalf("download just started: level = %v, want note", h.Level)
	}
	if h := embedHealth(cfg, now.Add(configuredFetchGrace+time.Minute)); h.Level != EmbedWarn || !strings.Contains(h.Problem, "offline") {
		t.Fatalf("download stalled: %+v, want a warning", h)
	}

	cfg.Default = true
	if h := embedHealth(cfg, now.Add(configuredFetchGrace+time.Minute)); h.Level != EmbedNote {
		t.Fatalf("default model stalled: level = %v, want note", h.Level)
	}
}

// A failed embedding call turns a healthy configuration into a warning;
// the next successful call clears it.
func TestEmbedHealthRuntimeFailure(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	e := EmbedderFromEnv()
	if e == nil {
		t.Fatal("no embedder")
	}
	boom := errors.New("connection refused")
	if !RecordEmbedResult(e.ModelID(), boom) {
		t.Error("first failure should be new")
	}
	if RecordEmbedResult(e.ModelID(), errors.New("connection refused")) {
		t.Error("the same failure again should not be new")
	}
	if RecordEmbedResult(e.ModelID(), errors.New("probe embedder: connection refused")) {
		t.Error("another wording of an ongoing failure should not be new")
	}
	h := EmbedHealthFromEnv()
	if h.Level != EmbedWarn || !strings.Contains(h.Problem, "connection refused") || !strings.Contains(h.Fix, "ollama pull") {
		t.Fatalf("after a failure: %+v", h)
	}
	RecordEmbedResult(e.ModelID(), ErrModelNotReady)
	if LastEmbedFailure(e.ModelID()) == nil {
		t.Error("ErrModelNotReady must not replace or clear a failure")
	}
	RecordEmbedResult(e.ModelID(), nil)
	if h := EmbedHealthFromEnv(); h.Level != EmbedOK {
		t.Fatalf("after a success: %+v, want ok", h)
	}
}

// WarnEmbedConfig names an inferred provider and warns on a broken
// setting, through warn so SHMEM_QUIET silences both.
func TestWarnEmbedConfig(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })

	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	WarnEmbedConfig()
	if !strings.Contains(buf.String(), "goes to ollama (from SHMEM_QA_PROVIDER)") {
		t.Errorf("inferred provider not named:\n%s", buf.String())
	}

	buf.Reset()
	t.Setenv("SHMEM_EMBED_MODEL", "potion-retrieval-64M")
	WarnEmbedConfig()
	if !strings.Contains(buf.String(), "warning [embedding]") || !strings.Contains(buf.String(), KeywordOnly) {
		t.Errorf("misspelled POTION name did not warn:\n%s", buf.String())
	}

	buf.Reset()
	warn.Reset()
	t.Setenv("SHMEM_QUIET", "1")
	WarnEmbedConfig()
	if buf.Len() != 0 {
		t.Errorf("SHMEM_QUIET did not silence:\n%s", buf.String())
	}
}
