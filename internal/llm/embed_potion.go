package llm

import (
	"context"
	"fmt"
	"strings"
	"sync"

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
// Model files are fetched from HuggingFace once and cached under
// os.UserCacheDir()/go-potion (or GO_POTION_HOME), so only the first use of a
// given model needs network access.
type PotionEmbedder struct {
	model potion.Model
	dims  int

	// The underlying encoder is immutable and safe for concurrent use, but
	// loading it costs a model read, so it is built once on first Embed
	// rather than in the constructor — a store that never recalls should not
	// pay to load a model.
	once    sync.Once
	encoder *potion.Potion
	loadErr error
}

// potionModels maps the names we accept in SHMEM_EMBED_MODEL onto the
// library's model constants. Both the bare size ("32M") and the full HuggingFace
// style name ("potion-retrieval-32M") resolve, because users will reasonably
// write either.
var potionModels = map[string]potion.Model{
	"potion-base-2m":       potion.BASE2M,
	"potion-base-4m":       potion.BASE4M,
	"potion-base-8m":       potion.BASE8M,
	"potion-base-32m":      potion.BASE32M,
	"potion-retrieval-32m": potion.RETRIEVAL32M,
	"potion-science-32m":   potion.SCIENCE32M,
	"potion-code-16m":      potion.CODE16M,
	"potion-code-16m-v2":   potion.CODE16MV2,
	"potion-multilingual":  potion.MULTILINGUAL128M,
	"base2m":               potion.BASE2M,
	"base4m":               potion.BASE4M,
	"base8m":               potion.BASE8M,
	"base32m":              potion.BASE32M,
	"retrieval32m":         potion.RETRIEVAL32M,
	"science32m":           potion.SCIENCE32M,
	"code16m":              potion.CODE16M,
	"code16mv2":            potion.CODE16MV2,
	"multilingual128m":     potion.MULTILINGUAL128M,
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

func (p *PotionEmbedder) load() error {
	p.once.Do(func() {
		enc, err := potion.New(context.Background(), p.model)
		if err != nil {
			p.loadErr = fmt.Errorf("load potion model %s: %w", p.model, err)
			return
		}
		p.encoder = enc
		p.dims = enc.Dimensions()
	})
	return p.loadErr
}

// Embed returns one embedding per input text, in the same order.
func (p *PotionEmbedder) Embed(texts []string) ([][]float32, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if err := p.load(); err != nil {
		return nil, err
	}
	embs, err := p.encoder.EncodeMany(texts)
	if err != nil {
		return nil, fmt.Errorf("potion encode: %w", err)
	}
	if len(embs) != len(texts) {
		return nil, fmt.Errorf("potion returned %d embeddings for %d texts", len(embs), len(texts))
	}
	return embs, nil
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
	if p.encoder == nil {
		return nil
	}
	return p.encoder.Close()
}
