package cli

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

const hookSettings = `{"hooks":{"Stop":[{"hooks":[{"type":"command","command":"shmem hook response"}]}]}}`

func TestCheckHooksCwd(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate from the developer's real hooks
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), hookSettings)
	if !checkHooks(dir) {
		t.Error("hooks in cwd settings.json not detected")
	}
}

func TestCheckHooksParentDirDoesNotApply(t *testing.T) {
	// Claude Code does not load a parent directory's .claude/settings.json
	// for sessions launched in a subdirectory, so status must not report
	// those hooks as configured there.
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".claude", "settings.json"), hookSettings)
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if checkHooks(sub) {
		t.Error("parent-dir hooks reported as configured in subdirectory, but Claude Code would not run them there")
	}
}

func TestCheckHooksLocalSettings(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, ".claude", "settings.local.json"), hookSettings)
	if !checkHooks(dir) {
		t.Error("hooks in settings.local.json not detected")
	}
}

func TestCheckHooksUserLevel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	writeFile(t, filepath.Join(home, ".claude", "settings.json"), hookSettings)
	// cwd outside $HOME so only the explicit user-level fallback can find it.
	if !checkHooks(t.TempDir()) {
		t.Error("user-level ~/.claude/settings.json hooks not detected")
	}
}

func TestCheckHooksAbsent(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir := t.TempDir()
	// A settings file without shmem hooks must not count.
	writeFile(t, filepath.Join(dir, ".claude", "settings.json"), `{"env":{"SHMEM_ROOT":"/x"}}`)
	if checkHooks(dir) {
		t.Error("settings.json without shmem hooks reported as configured")
	}
}

func TestCheckMCPWalkUp(t *testing.T) {
	t.Setenv("HOME", t.TempDir()) // isolate from the developer's real ~/.claude.json
	root := t.TempDir()
	writeFile(t, filepath.Join(root, ".mcp.json"), `{"mcpServers":{}}`)
	sub := filepath.Join(root, "a", "b")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if !checkMCP(sub) {
		t.Error(".mcp.json at project root not detected from subdirectory")
	}
	if checkMCP(t.TempDir()) {
		t.Error("reported MCP configured with no .mcp.json on the walk-up")
	}
}

func TestCheckMCPClaudeJSON(t *testing.T) {
	const remoteURL = "https://memory.example.com/mcp"
	cases := []struct {
		name       string
		claudeJSON string // %s is replaced by the launch directory
		want       bool
	}{
		{"user-scope stdio", `{"mcpServers":{"shmem":{"type":"stdio","command":"shmem-mcp"}}}`, true},
		{"user-scope stdio, absolute path", `{"mcpServers":{"mem":{"command":"/opt/bin/shmem-mcp"}}}`, true},
		{"user-scope stdio, Windows executable", `{"mcpServers":{"shmem":{"command":"shmem-mcp.exe"}}}`, true},
		{"local-scope http to a configured remote", `{"projects":{"%s":{"mcpServers":{"shmem":{"type":"http","url":"` + remoteURL + `/"}}}}}`, true},
		{"local scope of another directory", `{"projects":{"/elsewhere":{"mcpServers":{"shmem":{"command":"shmem-mcp"}}}}}`, false},
		{"user-scope server that is not shmem", `{"mcpServers":{"other":{"command":"npx"},"web":{"type":"http","url":"https://other.example.com/mcp"}}}`, false},
		{"no servers", `{"numStartups":3}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			root := t.TempDir()
			t.Setenv("SHMEM_ROOT", root)
			writeFile(t, filepath.Join(root, "remotes.json"), `{"version":1,"remotes":{"origin":{"url":"`+remoteURL+`"}}}`)
			cwd := t.TempDir()
			writeFile(t, filepath.Join(home, ".claude.json"), strings.ReplaceAll(tc.claudeJSON, "%s", cwd))
			if got := checkMCP(cwd); got != tc.want {
				t.Errorf("checkMCP = %v, want %v", got, tc.want)
			}
		})
	}
}

// fakeVectors stands in for the fact store's vector count.
type fakeVectors int

func (f fakeVectors) CountVectors(string) (int, error) { return int(f), nil }

// fakeOllama serves /api/embed, failing with 500 when fail is set.
func fakeOllama(t *testing.T, fail bool) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "model not found", http.StatusInternalServerError)
			return
		}
		w.Write([]byte(`{"embeddings":[[0.1,0.2]]}`))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestEmbedStatusLine(t *testing.T) {
	cases := []struct {
		name                     string
		model, embedProv, qaProv string
		ollamaFails              bool
		vectors, facts           int
		probe                    bool
		want                     string
	}{
		{
			name:  "turned off",
			model: "off",
			want:  "off (SHMEM_EMBED_MODEL=off)",
		},
		{
			name:  "unreachable on anthropic without override",
			model: "nomic-embed-text", qaProv: "anthropic",
			want: `unavailable — provider "anthropic" has no embeddings API (SHMEM_EMBED_PROVIDER is unset, so the provider came from SHMEM_QA_PROVIDER); set SHMEM_EMBED_PROVIDER=potion, ollama or openai`,
		},
		{
			name:  "working embedder reports coverage",
			model: "status-ok", embedProv: "ollama", vectors: 40, facts: 50, probe: true,
			want: "on (ollama/status-ok) — 40/50 facts embedded",
		},
		{
			name:  "nothing embedded yet",
			model: "status-cold", embedProv: "ollama", vectors: 0, facts: 50, probe: true,
			want: "on (ollama/status-cold) — 0/50 facts embedded (0%). Each recall embeds more of the rest",
		},
		{
			name:  "failing embedder is broken, not on",
			model: "status-fail", embedProv: "ollama", ollamaFails: true, facts: 50, probe: true,
			want: "broken (ollama/status-fail) — ",
		},
		{
			name:  "no-probe does not claim the embedder works",
			model: "status-noprobe", embedProv: "ollama", ollamaFails: true, vectors: 3, facts: 5,
			want: "configured (ollama/status-noprobe) — 3/5 facts embedded (60%); not checked (--no-probe)",
		},
		{
			name:      "a provider with no model is misconfigured, not off",
			embedProv: "ollama",
			want:      "misconfigured — SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL; " + llm.KeywordOnly,
		},
		{
			name:  "a misspelled POTION name is misconfigured",
			model: "potion-retrieval-64M", qaProv: "ollama",
			want: "misconfigured — SHMEM_EMBED_MODEL=potion-retrieval-64M is not a POTION model",
		},
		{
			name:  "an inferred provider is named on a working line",
			model: "status-inferred", qaProv: "ollama", vectors: 2, facts: 2, probe: true,
			want: "on (ollama/status-inferred) — 2/2 facts embedded. SHMEM_EMBED_PROVIDER is unset, so the provider came from SHMEM_QA_PROVIDER",
		},
		{
			name:  "embedder that cannot be created",
			model: "no-such-potion-model", embedProv: "potion", probe: true,
			want: `broken (potion/no-such-potion-model) — unknown potion model "no-such-potion-model"`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SHMEM_EMBED_MODEL", tc.model)
			t.Setenv("SHMEM_EMBED_PROVIDER", tc.embedProv)
			t.Setenv("SHMEM_QA_PROVIDER", tc.qaProv)
			t.Setenv("SHMEM_LLM_PROVIDER", "")
			// Embedders are cached per provider+model for the life of the
			// process, and an Ollama embedder keeps the URL it was built
			// with. Suffixing the model with this run's server keeps a
			// repeat run (-count=2) from reusing an embedder bound to a
			// server that has since closed.
			url := fakeOllama(t, tc.ollamaFails)
			model, want := tc.model, tc.want
			if (tc.embedProv == "ollama" || tc.embedProv == "" && tc.qaProv == "ollama") && tc.model != "" && !strings.HasPrefix(tc.model, "potion-") {
				model += "@" + url
				want = strings.Replace(want, tc.model, model, 1)
			}
			t.Setenv("SHMEM_EMBED_MODEL", model)
			t.Setenv("SHMEM_OLLAMA_URL", url)
			got := embedStatusLine(fakeVectors(tc.vectors), tc.facts, tc.probe)
			if !strings.HasPrefix(got, want) {
				t.Errorf("embedStatusLine() = %q, want prefix %q", got, want)
			}
		})
	}
}

// A failing embedder says recall is keyword-only and where to look.
func TestEmbedStatusLineBrokenSaysKeywordOnly(t *testing.T) {
	url := fakeOllama(t, true)
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "status-broken-fix@"+url)
	t.Setenv("SHMEM_OLLAMA_URL", url)
	got := embedStatusLine(fakeVectors(0), 5, true)
	for _, want := range []string{"broken (", llm.KeywordOnly, "ollama pull"} {
		if !strings.Contains(got, want) {
			t.Errorf("embedStatusLine() = %q, want it to contain %q", got, want)
		}
	}
}

// A server that accepts the connection but never answers is "not
// verified", never "on", and status says what it costs each recall.
func TestEmbedStatusLineNoAnswer(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-release }))
	t.Cleanup(srv.Close)
	t.Cleanup(func() { close(release) })
	prev := embedProbeTimeout
	embedProbeTimeout = 50 * time.Millisecond
	t.Cleanup(func() { embedProbeTimeout = prev })
	t.Setenv("SHMEM_EMBED_PROVIDER", "ollama")
	t.Setenv("SHMEM_EMBED_MODEL", "status-stall@"+srv.URL)
	t.Setenv("SHMEM_OLLAMA_URL", srv.URL)
	got := embedStatusLine(fakeVectors(0), 5, true)
	for _, want := range []string{"not verified (", "no answer within 50ms", "each recall waits up to 2m0s"} {
		if !strings.Contains(got, want) {
			t.Errorf("embedStatusLine() = %q, want it to contain %q", got, want)
		}
	}
}

// stallEmbedder never answers until released.
type stallEmbedder struct{ release chan struct{} }

func (stallEmbedder) ModelID() string { return "test:stall" }

func (s stallEmbedder) Embed([]string) ([][]float32, error) {
	<-s.release
	return nil, nil
}

// A stalled provider must not hang status, and no answer is "unverified",
// never "broken".
func TestProbeEmbedderTimesOut(t *testing.T) {
	e := stallEmbedder{release: make(chan struct{})}
	defer close(e.release)
	start := time.Now()
	probed, err := probeEmbedder(e, 50*time.Millisecond)
	if probed || err != nil {
		t.Fatalf("probeEmbedder = (%v, %v), want (false, nil)", probed, err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("probe took %s, want it bounded by the timeout", elapsed)
	}
}

// On by default means a fresh machine has no model yet. Status must say
// recall is keyword-only until it arrives and how it arrives, without
// probing (which would wait on the download) and without claiming "on" works.
func TestEmbedStatusLineDefaultModelNotDownloaded(t *testing.T) {
	t.Setenv("GO_POTION_HOME", t.TempDir())
	// CI sets SHMEM_EMBED_DOWNLOAD=off for every job; this test covers both.
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "")
	cfg := llm.EmbedConfig{Provider: llm.DefaultEmbedProvider, Model: llm.DefaultPotionModel, Default: true}

	// Under go test the default is off, so set what the default resolves
	// to: EmbedderFromEnv builds the embedder from the environment.
	t.Setenv("SHMEM_EMBED_MODEL", llm.DefaultPotionModel)
	t.Setenv("SHMEM_EMBED_PROVIDER", "potion")

	got := embedStatusLineFor(cfg, fakeVectors(0), 10, true)
	for _, want := range []string{"on (potion/potion-retrieval-32M, default)", "model not downloaded yet", "keyword-only", "shmem admin embed", "0/10 facts embedded"} {
		if !strings.Contains(got, want) {
			t.Errorf("embedStatusLineFor() = %q, want it to contain %q", got, want)
		}
	}

	if !strings.Contains(got, "downloads in the background on the next recall") {
		t.Errorf("before any attempt, status should say the download starts on the next recall, got %q", got)
	}

	// A recent attempt that hasn't produced a model is not "downloads on the
	// next recall": say it may still be running or have failed.
	if err := os.WriteFile(filepath.Join(os.Getenv("GO_POTION_HOME"), "RETRIEVAL32M.fetch-attempt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := embedStatusLineFor(cfg, fakeVectors(0), 10, true); !strings.Contains(got, "hasn't finished") || !strings.Contains(got, "30 minutes") {
		t.Errorf("after a recent attempt, status should say it hasn't finished, got %q", got)
	}

	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	if got := embedStatusLineFor(cfg, fakeVectors(0), 10, true); !strings.Contains(got, "SHMEM_EMBED_DOWNLOAD") {
		t.Errorf("with background download off, status should say so, got %q", got)
	}
}
