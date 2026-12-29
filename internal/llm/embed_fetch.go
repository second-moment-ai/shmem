package llm

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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
	return p.encoder.Load() != nil || potionLoadable(string(p.model), time.Now())
}

// potionLoadable reports whether Embed should load the model now: it is
// complete and aligned (PotionModelCached), or both files are present and
// no background fetch is under way, which is a model placed in the cache by
// hand. Loading that one aligns it, a one-time rewrite. Files present
// during a recent fetch are that fetch's, still being aligned, and are left
// to it.
func potionLoadable(model string, now time.Time) bool {
	if PotionModelCached(model) {
		return true
	}
	if !potionFilesPresent(model) {
		return false
	}
	at, retry := LastFetchAttempt(model)
	return !AutoFetchAllowed() || at.IsZero() || now.Sub(at) >= retry
}

// potionFilesPresent reports whether both files of the model are in the
// cache, aligned or not.
func potionFilesPresent(model string) bool {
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

// Model is the go-potion model name, as FetchPotionModel and
// LastFetchAttempt take it.
func (p *PotionEmbedder) Model() string { return string(p.model) }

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

// FetcherRegistered reports whether a model fetcher is registered, that is
// whether a missing model is downloaded without being asked. An HTTP
// server registers none for the default model.
func FetcherRegistered() bool {
	fetcherMu.Lock()
	defer fetcherMu.Unlock()
	return fetcher != nil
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
	removeStaleDownloads(string(m))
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

// PotionModelCached reports whether the named go-potion model is in the
// model cache, complete and ready to load without writing: both files
// present, and the weights already aligned (see safetensorsAligned).
// go-potion writes each file by temp file and rename, but it renames the
// tokenizer into place before it aligns the weights, a rewrite of the whole
// ~125 MB file; until that is done the model is not ready, so no read does
// the rewrite under its lock. A cache this process can't write never gets
// aligned, so there present files are enough.
func PotionModelCached(model string) bool {
	dir, err := potionCacheDir()
	if err != nil || !potionFilesPresent(model) {
		return false
	}
	weights := filepath.Join(dir, model, "model.safetensors")
	return safetensorsAligned(weights) || !dirWritable(filepath.Join(dir, model))
}

// safetensorsAligned reports whether the embeddings tensor in a safetensors
// file starts on go-potion's 4096-byte alignment boundary, which go-potion
// pads the header to after downloading. It mirrors the library's own check
// (alignSafetensors), which is not exported. A header it can't read counts
// as aligned: loading will report the real problem.
func safetensorsAligned(path string) bool {
	const alignment = 4096
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var size [8]byte
	if _, err := io.ReadFull(f, size[:]); err != nil {
		return true
	}
	n := binary.LittleEndian.Uint64(size[:])
	if n > 100<<20 {
		return true
	}
	header := make([]byte, n)
	if _, err := io.ReadFull(f, header); err != nil {
		return true
	}
	var tensors map[string]json.RawMessage
	if err := json.Unmarshal(header, &tensors); err != nil {
		return true
	}
	var emb struct {
		DataOffsets []uint64 `json:"data_offsets"`
	}
	if raw, ok := tensors["embeddings"]; !ok || json.Unmarshal(raw, &emb) != nil || len(emb.DataOffsets) != 2 {
		return true
	}
	return (8+n+emb.DataOffsets[0])%alignment == 0
}

// dirWritable reports whether a file can be created in dir (creating dir if
// needed).
func dirWritable(dir string) bool {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".shmem-write-check-*")
	if err != nil {
		return false
	}
	f.Close()
	os.Remove(f.Name())
	return true
}

// PotionCacheWritable reports whether the model cache can be written, which
// a download needs.
func PotionCacheWritable() bool {
	dir, err := potionCacheDir()
	return err == nil && dirWritable(dir)
}

// LastFetchAttempt returns when a background fetch of the named go-potion
// model was last started on this machine (zero if never), and the retry
// interval before the next one.
func LastFetchAttempt(model string) (time.Time, time.Duration) {
	dir, err := potionCacheDir()
	if err != nil {
		return time.Time{}, fetchRetry
	}
	fi, err := os.Stat(filepath.Join(dir, model+".fetch-attempt"))
	if err != nil {
		return time.Time{}, fetchRetry
	}
	return fi.ModTime(), fetchRetry
}

// removeStaleDownloads deletes temp files an interrupted download or align
// left in the model's cache directory. Only files older than an hour go, so
// a download running in another process keeps its temp file.
func removeStaleDownloads(model string) {
	dir, err := potionCacheDir()
	if err != nil {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(dir, model, "*.tmp-*"))
	for _, m := range matches {
		if fi, err := os.Stat(m); err == nil && time.Since(fi.ModTime()) > time.Hour {
			os.Remove(m)
		}
	}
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
