package llm

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	potion "github.com/trengrj/go-potion"
)

// ErrModelNotReady is returned (wrapped) by an embedder whose model is not
// downloaded yet. Callers treat it as "no embeddings for now": recall runs
// keyword-only and the index catches up once the model arrives.
var ErrModelNotReady = errors.New("embedding model not downloaded yet")

// Fetcher is implemented by embedders whose model has to be downloaded
// before they can embed.
type Fetcher interface {
	// Fetch downloads the model if needed, blocking until done or ctx ends.
	Fetch(ctx context.Context) error
}

// Readier is implemented by embedders that can say, without network or a
// model load, whether Embed would find their model.
type Readier interface {
	Ready() bool
}

// FetchEmbedder downloads e's model in the foreground when e needs one.
// A no-op for embedders without a local model.
func FetchEmbedder(ctx context.Context, e Embedder) error {
	if f, ok := e.(Fetcher); ok {
		return f.Fetch(ctx)
	}
	return nil
}

// EmbedderReady reports whether e can embed without first downloading its
// model. True for embedders without a local model.
func EmbedderReady(e Embedder) bool {
	if r, ok := e.(Readier); ok {
		return r.Ready()
	}
	return true
}

// Ready reports whether the model is loaded or on disk.
func (p *PotionEmbedder) Ready() bool {
	return p.encoder.Load() != nil || PotionModelCached(string(p.model))
}

var (
	fetcherMu sync.Mutex
	fetcher   func(model string)
)

// SetModelFetcher registers f to be called when an embedder needs a model
// that is not on disk. f gets the model name (as FetchPotionModel takes
// it) and must not block: it starts the download elsewhere, in a detached
// process or a goroutine of a long-lived one. With no fetcher registered
// (the default for libraries and tests) nothing is downloaded until
// FetchPotionModel is called.
func SetModelFetcher(f func(model string)) {
	fetcherMu.Lock()
	fetcher = f
	fetcherMu.Unlock()
}

// AutoFetchAllowed reports whether missing models may be downloaded in the
// background. SHMEM_EMBED_DOWNLOAD=off stops it, for machines that must not
// reach Hugging Face; a model placed in the cache by hand still loads.
func AutoFetchAllowed() bool {
	return !IsEmbedOff(os.Getenv("SHMEM_EMBED_DOWNLOAD"))
}

// requestFetch hands model to the registered fetcher, at most once per
// fetchRetry across every process sharing the model cache (see claimFetch).
func requestFetch(model string) {
	fetcherMu.Lock()
	f := fetcher
	fetcherMu.Unlock()
	if f == nil || !AutoFetchAllowed() || !claimFetch(model, time.Now()) {
		return
	}
	f(model)
}

// claimFetch records an attempt to fetch model, returning false when
// another one was recorded within fetchRetry. It keeps a burst of short
// CLI processes, or an offline machine, from starting a download per call.
// A cache that can't be written claims nothing: the download would fail.
func claimFetch(model string, now time.Time) bool {
	dir, err := potionCacheDir()
	if err != nil {
		return false
	}
	stamp := filepath.Join(dir, model+".fetch-attempt")
	if fi, err := os.Stat(stamp); err == nil && now.Sub(fi.ModTime()) < fetchRetry && fi.ModTime().Before(now.Add(time.Minute)) {
		return false
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	if err := os.WriteFile(stamp, nil, 0o644); err != nil {
		return false
	}
	_ = os.Chtimes(stamp, now, now)
	return true
}

// FetchPotionModel downloads the named potion model (a go-potion model
// name such as "RETRIEVAL32M", or any name SHMEM_EMBED_MODEL accepts) into
// the model cache, blocking until it is there or ctx ends. A model already
// on disk returns at once.
func FetchPotionModel(ctx context.Context, model string) error {
	m, err := potionModel(model)
	if err != nil {
		return err
	}
	if PotionModelCached(string(m)) {
		return nil
	}
	enc, err := potion.New(ctx, m)
	if err != nil {
		return fmt.Errorf("download potion model %s: %w", m, err)
	}
	return enc.Close()
}

// potionModel resolves a model name: a go-potion name, or one of the
// names SHMEM_EMBED_MODEL accepts.
func potionModel(name string) (potion.Model, error) {
	for _, m := range potion.Models() {
		if string(m) == name {
			return m, nil
		}
	}
	e, err := NewPotionEmbedder(name)
	if err != nil {
		return "", err
	}
	return e.model, nil
}

// PotionModelCached reports whether both files of the named go-potion model
// are in the model cache. go-potion writes each by temp file and rename, so
// a present file is a complete one.
func PotionModelCached(model string) bool {
	dir, err := potionCacheDir()
	if err != nil {
		return false
	}
	for _, f := range []string{"model.safetensors", "tokenizer.json"} {
		if fi, err := os.Stat(filepath.Join(dir, model, f)); err != nil || fi.Size() == 0 {
			return false
		}
	}
	return true
}

// potionCacheDir is where go-potion caches models: GO_POTION_HOME, else
// os.UserCacheDir()/go-potion. It mirrors the library's own resolution,
// which is not exported.
func potionCacheDir() (string, error) {
	if env := os.Getenv("GO_POTION_HOME"); env != "" {
		return env, nil
	}
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "go-potion"), nil
}
