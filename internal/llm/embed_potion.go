package llm

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	potion "github.com/trengrj/go-potion"
)

// PotionEmbedder computes static embeddings locally, in-process, with no
// daemon, no API key, no network at query time and no CGO.
//
// A static embedding is the L2-normalized mean of per-token vectors: no neural
// network runs at inference time, which is why a query embeds in microseconds
// instead of the ~5s an API round-trip costs. The trade is that embeddings are
// context-insensitive — the vector for a word does not depend on the words
// around it — so quality is below a true transformer encoder. Whether that
// costs retrieval accuracy is an empirical question; see
// benchmarks/retrieval_metrics_test.go for the harness that answers it.
//
// Model files are fetched from Hugging Face once and cached under
// os.UserCacheDir()/go-potion (or GO_POTION_HOME). Embed never downloads:
// when the model is not on disk it returns ErrModelNotReady at once and
// asks the registered ModelFetcher (see SetModelFetcher) to fetch it out of
// band, so no read or write waits on a ~125 MB download. FetchPotionModel
// downloads in the foreground.
type PotionEmbedder struct {
	model potion.Model

	// The encoder is immutable and safe for concurrent use. It is loaded
	// on first Embed rather than in the constructor (a store that never
	// recalls should not pay to load a model), and only once its files
	// are on disk.
	encoder atomic.Pointer[potion.Potion]
	mu      sync.Mutex
	loadErr error // files on disk but unreadable: permanent for the process
	asked   time.Time
	// missingUntil caches "not on disk" briefly, so a read that embeds
	// several times doesn't check the cache each time.
	missingUntil time.Time
}

// missingRecheck is how long a missing model is assumed still missing.
const missingRecheck = 5 * time.Second

// potionModels maps the names we accept in SHMEM_EMBED_MODEL onto the
// library's model constants. Both the bare size ("32M") and the full HuggingFace
// style name ("potion-retrieval-32M") resolve, because users will reasonably
// write either.
var potionModels = map[string]potion.Model{
	"potion-base-2m":           potion.BASE2M,
	"potion-base-4m":           potion.BASE4M,
	"potion-base-8m":           potion.BASE8M,
	"potion-base-32m":          potion.BASE32M,
	"potion-retrieval-32m":     potion.RETRIEVAL32M,
	"potion-science-32m":       potion.SCIENCE32M,
	"potion-code-16m":          potion.CODE16M,
	"potion-code-16m-v2":       potion.CODE16MV2,
	"potion-multilingual":      potion.MULTILINGUAL128M,
	"potion-multilingual-128m": potion.MULTILINGUAL128M,
	"base2m":                   potion.BASE2M,
	"base4m":                   potion.BASE4M,
	"base8m":                   potion.BASE8M,
	"base32m":                  potion.BASE32M,
	"retrieval32m":             potion.RETRIEVAL32M,
	"science32m":               potion.SCIENCE32M,
	"code16m":                  potion.CODE16M,
	"code16mv2":                potion.CODE16MV2,
	"multilingual128m":         potion.MULTILINGUAL128M,
}

// DefaultPotionModel is the retrieval-tuned member of the family. The base
// models are distilled for general similarity; this one is trained for the job
// shmem actually does.
const DefaultPotionModel = "potion-retrieval-32M"

// NewPotionEmbedder returns an embedder for the named POTION model. An empty
// name selects DefaultPotionModel.
func NewPotionEmbedder(model string) (*PotionEmbedder, error) {
	if model == "" {
		model = DefaultPotionModel
	}
	key := strings.ToLower(strings.TrimSpace(model))
	m, ok := potionModels[key]
	if !ok {
		return nil, fmt.Errorf("unknown potion model %q (try %s)", model, DefaultPotionModel)
	}
	return &PotionEmbedder{model: m}, nil
}

// fetchRetry is how long a process waits before asking for a fetch of
// the same missing model again, and how long a fetch claim (see
// claimFetch) holds off other processes.
const fetchRetry = 30 * time.Minute

func (p *PotionEmbedder) load() (*potion.Potion, error) {
	if enc := p.encoder.Load(); enc != nil {
		return enc, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if enc := p.encoder.Load(); enc != nil {
		return enc, nil
	}
	if p.loadErr != nil {
		return nil, p.loadErr
	}
	if time.Now().Before(p.missingUntil) {
		return nil, fmt.Errorf("%w: potion %s", ErrModelNotReady, p.model)
	}
	if !potionLoadable(string(p.model), time.Now()) {
		p.missingUntil = time.Now().Add(missingRecheck)
		if time.Since(p.asked) > fetchRetry {
			p.asked = time.Now()
			requestFetch(string(p.model))
		}
		return nil, fmt.Errorf("%w: potion %s", ErrModelNotReady, p.model)
	}
	// Both files are on disk, so New reads them and makes no request. A
	// model placed in the cache by hand is aligned here, once (see
	// potionLoadable).
	enc, err := potion.New(context.Background(), p.model)
	if err != nil {
		p.loadErr = fmt.Errorf("load potion model %s: %w", p.model, err)
		return nil, p.loadErr
	}
	p.encoder.Store(enc)
	return enc, nil
}

// Embed returns one embedding per input text, in the same order. It
// returns an error wrapping ErrModelNotReady when the model is not
// downloaded yet.
func (p *PotionEmbedder) Embed(texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	enc, err := p.load()
	if err != nil {
		return nil, err
	}
	embs, err := enc.EncodeMany(texts)
	if err != nil {
		return nil, fmt.Errorf("potion encode: %w", err)
	}
	if len(embs) != len(texts) {
		return nil, fmt.Errorf("potion returned %d embeddings for %d texts", len(embs), len(texts))
	}
	return embs, nil
}

// Fetch downloads the model if it is not on disk yet, blocking until it
// is or ctx ends. Embed is usable once it returns nil.
func (p *PotionEmbedder) Fetch(ctx context.Context) error {
	return FetchPotionModel(ctx, string(p.model))
}

// ModelID keys persisted vectors, so it has to change whenever the vector
// space does — switching models must re-embed rather than silently mixing two
// incompatible spaces.
func (p *PotionEmbedder) ModelID() string {
	return "potion:" + string(p.model)
}

// Close releases the loaded model. Safe to call when the model was never
// loaded.
func (p *PotionEmbedder) Close() error {
	enc := p.encoder.Swap(nil)
	if enc == nil {
		return nil
	}
	return enc.Close()
}
