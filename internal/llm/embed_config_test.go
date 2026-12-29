package llm

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func envOf(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestResolveEmbedConfig(t *testing.T) {
	cases := []struct {
		name      string
		env       map[string]string
		underTest bool
		want      EmbedConfig
	}{
		{
			name: "default is local potion",
			env:  map[string]string{},
			want: EmbedConfig{Provider: "potion", Model: DefaultPotionModel, Default: true},
		},
		{
			name: "default ignores the QA provider, which may have no embeddings API",
			env:  map[string]string{"SHMEM_QA_PROVIDER": "anthropic", "SHMEM_LLM_PROVIDER": "anthropic"},
			want: EmbedConfig{Provider: "potion", Model: DefaultPotionModel, Default: true},
		},
		{
			name: "potion provider without a model takes the default model",
			env:  map[string]string{"SHMEM_EMBED_PROVIDER": "potion"},
			want: EmbedConfig{Provider: "potion", Model: DefaultPotionModel, Default: true},
		},
		{
			name: "a configured model is kept, with the provider chain as before",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "nomic-embed-text", "SHMEM_QA_PROVIDER": "ollama"},
			want: EmbedConfig{Provider: "ollama", Model: "nomic-embed-text", InferredFrom: "SHMEM_QA_PROVIDER"},
		},
		{
			name: "a non-POTION model with no provider anywhere is inferred to be ollama",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "nomic-embed-text"},
			want: EmbedConfig{Provider: "ollama", Model: "nomic-embed-text", InferredFrom: "the default"},
		},
		{
			name: "a misspelled POTION name is a misconfiguration, not a model for the QA provider",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "potion-retrieval-64M", "SHMEM_QA_PROVIDER": "ollama"},
			want: EmbedConfig{Off: true, Misconfigured: true,
				Reason: "SHMEM_EMBED_MODEL=potion-retrieval-64M is not a POTION model shmem knows (try " + DefaultPotionModel + ")"},
		},
		{
			name: "a configured model and provider override the default",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "text-embedding-3-small", "SHMEM_EMBED_PROVIDER": "openai"},
			want: EmbedConfig{Provider: "openai", Model: "text-embedding-3-small"},
		},
		{
			name: "a POTION model name implies the potion provider",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "potion-retrieval-32M", "SHMEM_QA_PROVIDER": "anthropic"},
			want: EmbedConfig{Provider: "potion", Model: "potion-retrieval-32M"},
		},
		{
			name: "an explicit provider still wins over the inference",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "potion-base-8m", "SHMEM_EMBED_PROVIDER": "ollama"},
			want: EmbedConfig{Provider: "ollama", Model: "potion-base-8m"},
		},
		{
			name: "SHMEM_EMBED_MODEL=off turns it off",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "off"},
			want: EmbedConfig{Off: true, Reason: "SHMEM_EMBED_MODEL=off"},
		},
		{
			name: "off is case-insensitive and has synonyms",
			env:  map[string]string{"SHMEM_EMBED_MODEL": "None"},
			want: EmbedConfig{Off: true, Reason: "SHMEM_EMBED_MODEL=None"},
		},
		{
			name: "SHMEM_EMBED_PROVIDER=off turns it off too",
			env:  map[string]string{"SHMEM_EMBED_PROVIDER": "off"},
			want: EmbedConfig{Off: true, Reason: "SHMEM_EMBED_PROVIDER=off"},
		},
		{
			name: "another provider has no default model",
			env:  map[string]string{"SHMEM_EMBED_PROVIDER": "ollama"},
			want: EmbedConfig{Off: true, Misconfigured: true, Reason: "SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL"},
		},
		{
			name:      "off under go test unless asked for",
			env:       map[string]string{},
			underTest: true,
			want:      EmbedConfig{Off: true, Reason: "off under go test unless SHMEM_EMBED_MODEL is set"},
		},
		{
			name:      "a test that sets a model gets it",
			env:       map[string]string{"SHMEM_EMBED_MODEL": "potion-base-8m", "SHMEM_EMBED_PROVIDER": "potion"},
			underTest: true,
			want:      EmbedConfig{Provider: "potion", Model: "potion-base-8m"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := resolveEmbedConfig(envOf(tc.env), tc.underTest); got != tc.want {
				t.Errorf("resolveEmbedConfig() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// Tests must never download a model: with nothing configured, go test
// resolves to off.
func TestEmbedderFromEnvOffUnderTest(t *testing.T) {
	resetEmbedderCache(t)
	t.Setenv("SHMEM_EMBED_MODEL", "")
	t.Setenv("SHMEM_EMBED_PROVIDER", "")
	if e := EmbedderFromEnv(); e != nil {
		t.Fatalf("EmbedderFromEnv() = %v under go test with nothing set, want nil", e)
	}
}

// A missing model must never make a read or write wait: Embed returns
// ErrModelNotReady at once and asks the fetcher, once per retry interval
// across processes.
func TestPotionEmbedderMissingModelDoesNotBlock(t *testing.T) {
	t.Setenv("GO_POTION_HOME", t.TempDir())
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "")
	var asked []string
	SetModelFetcher(func(m string) { asked = append(asked, m) })
	t.Cleanup(func() { SetModelFetcher(nil) })

	e, err := NewPotionEmbedder("")
	if err != nil {
		t.Fatal(err)
	}
	if e.Ready() {
		t.Fatal("Ready() = true with an empty model cache")
	}
	start := time.Now()
	_, err = e.Embed([]string{"hello"})
	if !errors.Is(err, ErrModelNotReady) {
		t.Fatalf("Embed() error = %v, want ErrModelNotReady", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Embed() took %v with no model; it must not wait on a download", d)
	}
	if len(asked) != 1 || asked[0] != "RETRIEVAL32M" {
		t.Fatalf("fetcher asked for %v, want [RETRIEVAL32M]", asked)
	}

	// Another embedder (another process, in effect) within the retry
	// interval does not start a second download.
	e2, _ := NewPotionEmbedder("")
	if _, err := e2.Embed([]string{"hello"}); !errors.Is(err, ErrModelNotReady) {
		t.Fatalf("Embed() error = %v, want ErrModelNotReady", err)
	}
	if len(asked) != 1 {
		t.Fatalf("fetcher asked %d times, want 1 within the retry interval", len(asked))
	}
}

func TestPotionFetchOffByEnv(t *testing.T) {
	t.Setenv("GO_POTION_HOME", t.TempDir())
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	called := false
	SetModelFetcher(func(string) { called = true })
	t.Cleanup(func() { SetModelFetcher(nil) })

	e, _ := NewPotionEmbedder("")
	if _, err := e.Embed([]string{"x"}); !errors.Is(err, ErrModelNotReady) {
		t.Fatalf("Embed() error = %v, want ErrModelNotReady", err)
	}
	if called {
		t.Fatal("SHMEM_EMBED_DOWNLOAD=off still started a download")
	}
}

func TestClaimFetchExpires(t *testing.T) {
	t.Setenv("GO_POTION_HOME", t.TempDir())
	now := time.Now()
	if !claimFetch("M", now) {
		t.Fatal("first claim refused")
	}
	if claimFetch("M", now.Add(time.Minute)) {
		t.Fatal("second claim within the retry interval granted")
	}
	if !claimFetch("M", now.Add(fetchRetry+time.Minute)) {
		t.Fatal("claim after the retry interval refused")
	}
}

func TestPotionModelCached(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GO_POTION_HOME", home)
	if PotionModelCached("RETRIEVAL32M") {
		t.Fatal("empty cache reported as cached")
	}
	dir := filepath.Join(home, "RETRIEVAL32M")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"model.safetensors", "tokenizer.json"} {
		if err := os.WriteFile(filepath.Join(dir, f), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if !PotionModelCached("RETRIEVAL32M") {
		t.Fatal("cache with both files reported as missing")
	}
}

func TestFetchEmbedderNoopWithoutLocalModel(t *testing.T) {
	e := NewOllamaEmbedder("m", "http://127.0.0.1:1")
	if err := FetchEmbedder(context.Background(), e); err != nil {
		t.Fatalf("FetchEmbedder() = %v for an embedder without a local model", err)
	}
	if !EmbedderReady(e) {
		t.Fatal("EmbedderReady() = false for an embedder without a local model")
	}
}

// writeSafetensors writes a minimal safetensors file whose header is padded
// with pad spaces.
func writeSafetensors(t *testing.T, path string, pad int) {
	t.Helper()
	header := `{"embeddings":{"dtype":"F32","shape":[1],"data_offsets":[0,4]}}` + strings.Repeat(" ", pad)
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.LittleEndian, uint64(len(header)))
	buf.WriteString(header)
	buf.Write([]byte{0, 0, 0, 0})
	if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
}

// go-potion renames the tokenizer into place before it aligns the weights,
// a rewrite of the whole file. Until the weights are aligned the model is
// not ready, so no read does that rewrite under its lock.
func TestPotionModelCachedWaitsForAlignment(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GO_POTION_HOME", home)
	dir := filepath.Join(home, "RETRIEVAL32M")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokenizer.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	weights := filepath.Join(dir, "model.safetensors")
	writeSafetensors(t, weights, 0)
	if PotionModelCached("RETRIEVAL32M") {
		t.Fatal("unaligned weights reported as ready")
	}
	base := len(`{"embeddings":{"dtype":"F32","shape":[1],"data_offsets":[0,4]}}`)
	writeSafetensors(t, weights, 4096-(8+base)%4096)
	if !PotionModelCached("RETRIEVAL32M") {
		t.Fatal("aligned weights reported as missing")
	}
}

func TestRemoveStaleDownloads(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GO_POTION_HOME", home)
	dir := filepath.Join(home, "M")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	old, fresh := filepath.Join(dir, "model.safetensors.tmp-1"), filepath.Join(dir, "model.safetensors.tmp-2")
	for _, p := range []string{old, fresh} {
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	past := time.Now().Add(-2 * time.Hour)
	_ = os.Chtimes(old, past, past)
	removeStaleDownloads("M")
	if _, err := os.Stat(old); err == nil {
		t.Error("stale temp file kept")
	}
	if _, err := os.Stat(fresh); err != nil {
		t.Error("recent temp file (a download in progress) removed")
	}
}

// A model placed in the cache by hand (the offline route) loads, and is
// aligned then, unless a background fetch is under way and owns the files.
func TestPotionLoadableHandPlacedModel(t *testing.T) {
	home := t.TempDir()
	t.Setenv("GO_POTION_HOME", home)
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "")
	dir := filepath.Join(home, "RETRIEVAL32M")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "tokenizer.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeSafetensors(t, filepath.Join(dir, "model.safetensors"), 0)
	now := time.Now()
	if !potionLoadable("RETRIEVAL32M", now) {
		t.Fatal("hand-placed unaligned model with no fetch under way should load")
	}
	if !claimFetch("RETRIEVAL32M", now) {
		t.Fatal("claim refused")
	}
	if potionLoadable("RETRIEVAL32M", now) {
		t.Fatal("files of a fetch under way should be left to it")
	}
	t.Setenv("SHMEM_EMBED_DOWNLOAD", "off")
	if !potionLoadable("RETRIEVAL32M", now) {
		t.Fatal("with downloads off no fetch can own the files; they should load")
	}
}
