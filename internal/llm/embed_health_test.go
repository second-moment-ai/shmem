package llm

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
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
	resetWritableCache()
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
		{"configured POTION model not fetched yet is a note", map[string]string{"SHMEM_EMBED_MODEL": "potion-base-8m"}, EmbedNote, "on the next recall"},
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

// The default model (off under go test, so built by hand here) is a note
// whatever keeps it away: nobody chose it. With downloads off it can't
// arrive, so the note says how to get it or turn embeddings off.
func TestEmbedHealthDefaultModel(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	cfg := EmbedConfig{Provider: DefaultEmbedProvider, Model: DefaultPotionModel, Default: true}
	if h := embedHealth(cfg, time.Now()); h.Level != EmbedNote || !strings.Contains(h.Label, "default") {
		t.Fatalf("default model not fetched yet: %+v, want a note", h)
	}
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	h := embedHealth(cfg, time.Now())
	if h.Level != EmbedNote || !strings.Contains(h.Fix, "SHMEM_EMBED_MODEL=off") {
		t.Fatalf("default model with downloads off: %+v, want a note naming SHMEM_EMBED_MODEL=off", h)
	}
}

// The writability check writes a file, and recall asks on every call while
// the model is missing, so its answer stands for a minute.
func TestPotionCacheWritableCached(t *testing.T) {
	clearEmbedEnv(t)
	home := filepath.Join(t.TempDir(), "cache")
	t.Setenv("GO_POTION_HOME", home)
	now := time.Now()
	if !potionCacheWritableCached(now) {
		t.Fatal("fresh directory should be writable")
	}
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(home, 0o755) })
	if !potionCacheWritableCached(now.Add(30 * time.Second)) {
		t.Error("within the minute the cached answer should stand")
	}
	if PotionCacheWritable() {
		t.Skip("directory still writable after chmod (running as root?)")
	}
	if potionCacheWritableCached(now.Add(writableCheckTTL + time.Second)) {
		t.Error("after the minute the check should run again")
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
	if h := embedHealth(cfg, now); h.Level != EmbedNote || !strings.Contains(h.Problem, "downloading") {
		t.Fatalf("download just started: %+v, want a downloading note", h)
	}
	h1 := embedHealth(cfg, now.Add(configuredFetchGrace+time.Minute))
	if h1.Level != EmbedWarn || !strings.Contains(h1.Problem, "offline") {
		t.Fatalf("download stalled: %+v, want a warning", h1)
	}
	// Warnings print once per distinct text, so the text must not change
	// as the download stays stalled.
	if h2 := embedHealth(cfg, now.Add(configuredFetchGrace+3*time.Minute)); h2.Message() != h1.Message() {
		t.Errorf("stalled warning changed over time:\n%s\n%s", h1.Message(), h2.Message())
	}
	// Past the retry interval the stamp is stale: the next recall starts
	// another download, so it is no longer stalled.
	if h := embedHealth(cfg, now.Add(fetchRetry+time.Minute)); h.Level != EmbedNote || !strings.Contains(h.Problem, "next recall") {
		t.Fatalf("stale stamp: %+v, want a next-recall note", h)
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

// WarnEmbedConfig warns on a broken setting, through warn so SHMEM_QUIET
// silences it. A working embedder with an inferred provider is an Info
// for status, not a warning; a failed call is the index's to warn about.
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
	if buf.Len() != 0 {
		t.Errorf("inferred provider on a working setup warned:\n%s", buf.String())
	}
	if h := EmbedHealthFromEnv(); h.Level != EmbedOK || !strings.Contains(h.Info, "came from SHMEM_QA_PROVIDER") {
		t.Errorf("inferred provider: %+v, want ok with an Info naming the source", h)
	}
	e := EmbedderFromEnv()
	RecordEmbedResult(e.ModelID(), errors.New("connection refused"))
	t.Cleanup(func() { RecordEmbedResult(e.ModelID(), nil) })
	WarnEmbedConfig()
	if buf.Len() != 0 {
		t.Errorf("a runtime failure warned from WarnEmbedConfig:\n%s", buf.String())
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

// Provider errors can carry a whole response body. The note and warnings
// get one line (a blank line would end an agent note early), cut short;
// errors.Is still sees the original.
func TestEmbedFailureTextIsCleaned(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "nomic-embed-text")
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	e := EmbedderFromEnv()
	sentinel := errors.New("status 502")
	body := fmt.Errorf("%w:\n\n<html>\n<body>%s</body>\n</html>", sentinel, strings.Repeat("x", 500))
	RecordEmbedResult(e.ModelID(), body)
	t.Cleanup(func() { RecordEmbedResult(e.ModelID(), nil) })
	h := EmbedHealthFromEnv()
	if strings.Contains(h.Problem, "\n") || len([]rune(h.Problem)) > maxEmbedErrLen+1 {
		t.Errorf("problem not cleaned (%d runes): %q", len([]rune(h.Problem)), h.Problem)
	}
	if !strings.HasPrefix(h.Problem, "status 502: <html> <body>") {
		t.Errorf("problem = %q", h.Problem)
	}
	if !errors.Is(LastEmbedFailure(e.ModelID()), sentinel) {
		t.Error("cleaning lost the wrapped error")
	}
	if w := EmbedFailureWarning("embedding the query failed", body); strings.Contains(w, "\n") {
		t.Errorf("warning has a line break: %q", w)
	}
}

// The MCP server and the dashboard probe an HTTP embedder at start, so a
// server that is down shows in stats before the first recall. POTION is
// not probed.
func TestProbeConfiguredEmbedder(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "model not found", http.StatusNotFound)
	}))
	t.Cleanup(srv.Close)
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "probe-at-start")
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
	var buf bytes.Buffer
	warn.Reset()
	warn.SetOutput(&buf)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
	r := ProbeConfiguredEmbedder(5*time.Second, true)
	if !r.Ran || !r.Answered || r.Err == nil {
		t.Fatalf("%+v, want a failed probe", r)
	}
	// The first recall will find the failure recorded and stay quiet, so
	// the probe warns for it.
	if n := strings.Count(buf.String(), "warning [embedding]"); n != 1 {
		t.Errorf("want one stderr warning from the probe, got %d:\n%s", n, buf.String())
	}
	t.Cleanup(func() { RecordEmbedResult(EmbedderFromEnv().ModelID(), nil) })
	if h := EmbedHealthFromEnv(); h.Level != EmbedWarn {
		t.Errorf("after a failed startup probe: %+v, want a warning", h)
	}

	t.Setenv("SHMEM_EMBED_PROVIDER", "")
	t.Setenv("SHMEM_EMBED_MODEL", "potion-base-8m")
	if r := ProbeConfiguredEmbedder(time.Second, true); r.Ran {
		t.Error("POTION was probed")
	}
}

// When SHMEM_EMBED_PROVIDER is unset and the inferred provider fails, the
// warning says where it came from: the likeliest cause is a wrong pick.
func TestEmbedHealthInferredProviderFailing(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "inferred-failing")
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	e := EmbedderFromEnv()
	RecordEmbedResult(e.ModelID(), errors.New("connection refused"))
	t.Cleanup(func() { RecordEmbedResult(e.ModelID(), nil) })
	if h := EmbedHealthFromEnv(); h.Level != EmbedWarn || !strings.Contains(h.Problem, "came from SHMEM_QA_PROVIDER") {
		t.Errorf("inferred and failing: %+v, want the source named", h)
	}
}

// With no OpenAI key the fix says where the key goes.
func TestEmbedHealthOpenAINoKeyFix(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_PROVIDER", "openai")
	t.Setenv("SHMEM_EMBED_MODEL", "text-embedding-3-small")
	if h := EmbedHealthFromEnv(); h.Level != EmbedWarn || !strings.Contains(h.Fix, "OPENAI_API_KEY") {
		t.Errorf("openai with no key: %+v, want a fix naming OPENAI_API_KEY", h)
	}
}

// Install marks a model on its way as fine; only those notes are Pending.
func TestEmbedHealthPending(t *testing.T) {
	resetEmbedderCache(t)
	clearEmbedEnv(t)
	cfg := EmbedConfig{Provider: DefaultEmbedProvider, Model: DefaultPotionModel, Default: true}
	if h := embedHealth(cfg, time.Now()); !h.Pending {
		t.Errorf("default model to download: %+v, want Pending", h)
	}
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	if h := embedHealth(cfg, time.Now()); h.Pending {
		t.Errorf("default model with downloads off: %+v, want not Pending", h)
	}
}

// The Hugging Face name of the multilingual model is a POTION name, not a
// misspelling.
func TestPotionMultilingualName(t *testing.T) {
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "potion-multilingual-128M")
	if cfg := EmbedConfigFromEnv(); cfg.Off || cfg.Provider != "potion" {
		t.Errorf("potion-multilingual-128M: %+v, want potion", cfg)
	}
}

// The stderr warning for a failing call names an inferred provider's
// source too.
func TestEmbedFailureWarningNamesInferredProvider(t *testing.T) {
	clearEmbedEnv(t)
	t.Setenv("SHMEM_EMBED_MODEL", "inferred-warning")
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
	w := EmbedFailureWarning("embedding the query failed", errors.New("connection refused"))
	if !strings.Contains(w, "came from SHMEM_QA_PROVIDER") || !strings.Contains(w, KeywordOnly) {
		t.Errorf("warning = %q", w)
	}
}

// The default model goes by several names; each gets its size.
func TestIsDefaultPotionModel(t *testing.T) {
	for name, want := range map[string]bool{"potion-retrieval-32M": true, "retrieval32m": true, "potion-base-2M": false, "nomic-embed-text": false} {
		if got := IsDefaultPotionModel(name); got != want {
			t.Errorf("IsDefaultPotionModel(%q) = %v, want %v", name, got, want)
		}
	}
}
