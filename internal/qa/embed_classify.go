package qa

import (
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// The embedding router (Experiment.Classifier "embed") classifies a
// question by its nearest hand-written exemplar (embedExemplars) under a
// static embedding, in place of ClassifyQuestion's regex lists.
//
// A question's score for a type is its best cosine similarity to any of
// that type's exemplars. The best type wins only when its score is at
// least embedRouterThreshold and beats the best score of every other type
// by at least embedRouterMargin; otherwise the router abstains and the
// question is QuestionDefault, as when no regex matches.
//
// Vectors are compared as they come from the model, normalised to unit
// length. Subtracting the mean exemplar vector first (centring) was tried
// and left out: on the held-out tables in embed_classify_test.go it was
// one question better on one table and one worse on the other.
//
// Everything here is deterministic: the model is static, the exemplars are
// a fixed table embedded in a fixed order, and ties go to the type listed
// first in embedRouterTypes.
const (
	// EmbedRouterModel is the POTION model the router embeds with. Of the
	// two base models tried, potion-base-8m (about 30 MB) routed clearly
	// worse on the held-out tables than potion-base-32m (about 125 MB): at
	// each model's best setting, right minus wrongly typed was 16 against
	// 21 of 52 on table A. Its files are fetched once into the go-potion
	// cache (GO_POTION_HOME, else the user cache dir).
	EmbedRouterModel = "potion-base-32m"

	// embedRouterThreshold is the least cosine similarity to the nearest
	// exemplar at which the router commits to a type, and
	// embedRouterMargin how far that type's score must exceed the best
	// score of any other type. Both were read off TestEmbedRouterSweep on
	// held-out table A: the setting with the most questions routed right
	// minus questions routed to a wrong non-default type (a wrong type
	// moves the fact budget for no reason; an abstention only falls back
	// to default), ties going to fewer wrong types and then the higher
	// threshold. The margin does nearly all the work; any threshold from
	// 0 to 0.35 gives the same routing on both tables.
	embedRouterThreshold = 0.35
	embedRouterMargin    = 0.08
)

// embedRouterTypes fixes the order exemplars are embedded in and the
// tie-break between types.
var embedRouterTypes = []QuestionType{
	QuestionSelf, QuestionAggregative, QuestionTemporal,
	QuestionPreference, QuestionKnowledgeUpdate, QuestionDefault,
}

// textEmbedder is the part of llm.PotionEmbedder the router uses.
type textEmbedder interface {
	Embed([]string) ([][]float32, error)
}

// EmbedClassifyTrace records one embedding-router decision.
type EmbedClassifyTrace struct {
	Model string `json:"model"`
	// Best is the type of the nearest exemplar and BestScore its cosine; BestExemplar is that exemplar. Runner and RunnerScore are the
	// best other type.
	Best         QuestionType `json:"best"`
	BestScore    float64      `json:"best_score"`
	BestExemplar string       `json:"best_exemplar"`
	Runner       QuestionType `json:"runner"`
	RunnerScore  float64      `json:"runner_score"`
	// Abstain is "below threshold" or "margin" when the router fell back
	// to the default type; "" when it chose Best.
	Abstain string `json:"abstain,omitempty"`
	// Ms is the time to embed and score the question (the one-off
	// exemplar embedding is not included).
	Ms float64 `json:"ms"`
}

// embedClassifier is a nearest-exemplar classifier over one embedder.
type embedClassifier struct {
	model     string
	threshold float64
	margin    float64
	center    bool
	exemplars map[QuestionType][]string

	newEmbedder func() (textEmbedder, error)

	once    sync.Once
	err     error
	emb     textEmbedder
	mean    []float64
	vecs    [][]float64
	labels  []QuestionType
	sources []string
}

func newEmbedClassifier(model string, threshold, margin float64, center bool, newEmbedder func() (textEmbedder, error)) *embedClassifier {
	return &embedClassifier{model: model, threshold: threshold, margin: margin, center: center, exemplars: embedExemplars, newEmbedder: newEmbedder}
}

// potionEmbedder returns a constructor for the named POTION model.
func potionEmbedder(model string) func() (textEmbedder, error) {
	return func() (textEmbedder, error) {
		e, err := llm.NewPotionEmbedder(model)
		if err != nil {
			return nil, err
		}
		return e, nil
	}
}

// routerClassifier is the process-wide router; its exemplars are embedded
// on first use.
var routerClassifier = newEmbedClassifier(EmbedRouterModel, embedRouterThreshold, embedRouterMargin, false, potionEmbedder(EmbedRouterModel))

// init embeds the exemplars once.
func (c *embedClassifier) init() error {
	c.once.Do(func() {
		emb, err := c.newEmbedder()
		if err != nil {
			c.err = err
			return
		}
		var texts []string
		for _, qt := range embedRouterTypes {
			for _, s := range c.exemplars[qt] {
				texts = append(texts, s)
				c.labels = append(c.labels, qt)
			}
		}
		raw, err := emb.Embed(texts)
		if err != nil {
			c.err = err
			return
		}
		if len(raw) != len(texts) || len(raw) == 0 {
			c.err = fmt.Errorf("embedded %d of %d exemplars", len(raw), len(texts))
			return
		}
		vecs := make([][]float64, len(raw))
		for i, v := range raw {
			vecs[i] = toFloat64(v)
		}
		if c.center {
			c.mean = make([]float64, len(vecs[0]))
			for _, v := range vecs {
				for j := range v {
					c.mean[j] += v[j]
				}
			}
			for j := range c.mean {
				c.mean[j] /= float64(len(vecs))
			}
		}
		for i := range vecs {
			vecs[i] = c.prepare(vecs[i])
		}
		c.emb, c.vecs, c.sources = emb, vecs, texts
	})
	return c.err
}

// prepare subtracts the mean exemplar vector from v when the classifier
// centres (only the sweep test does), and normalises it to unit length.
func (c *embedClassifier) prepare(v []float64) []float64 {
	out := make([]float64, len(v))
	copy(out, v)
	if c.mean != nil {
		for j := range out {
			out[j] -= c.mean[j]
		}
	}
	var n float64
	for _, x := range out {
		n += x * x
	}
	if n = math.Sqrt(n); n > 0 {
		for j := range out {
			out[j] /= n
		}
	}
	return out
}

func toFloat64(v []float32) []float64 {
	out := make([]float64, len(v))
	for i, x := range v {
		out[i] = float64(x)
	}
	return out
}

// classify returns the router's type for question and its trace, or an
// error when the embedder is unavailable.
func (c *embedClassifier) classify(question string) (QuestionType, EmbedClassifyTrace, error) {
	if err := c.init(); err != nil {
		return QuestionDefault, EmbedClassifyTrace{}, err
	}
	start := time.Now()
	raw, err := c.emb.Embed([]string{question})
	if err != nil || len(raw) != 1 {
		if err == nil {
			err = fmt.Errorf("embedded %d vectors for one question", len(raw))
		}
		return QuestionDefault, EmbedClassifyTrace{}, err
	}
	q := c.prepare(toFloat64(raw[0]))
	best := map[QuestionType]float64{}
	bestIdx := map[QuestionType]int{}
	for i, v := range c.vecs {
		var s float64
		for j := range v {
			s += v[j] * q[j]
		}
		l := c.labels[i]
		if cur, ok := best[l]; !ok || s > cur {
			best[l], bestIdx[l] = s, i
		}
	}
	tr := EmbedClassifyTrace{Model: c.model, BestScore: math.Inf(-1), RunnerScore: math.Inf(-1)}
	for _, qt := range embedRouterTypes {
		s, ok := best[qt]
		if !ok {
			continue
		}
		switch {
		case s > tr.BestScore:
			tr.Runner, tr.RunnerScore = tr.Best, tr.BestScore
			tr.Best, tr.BestScore = qt, s
		case s > tr.RunnerScore:
			tr.Runner, tr.RunnerScore = qt, s
		}
	}
	tr.BestExemplar = c.sources[bestIdx[tr.Best]]
	if math.IsInf(tr.RunnerScore, -1) {
		tr.RunnerScore = 0
	}
	got := tr.Best
	switch {
	case tr.BestScore < c.threshold:
		tr.Abstain, got = "below threshold", QuestionDefault
	case tr.BestScore-tr.RunnerScore < c.margin:
		tr.Abstain, got = "margin", QuestionDefault
	}
	tr.Ms = float64(time.Since(start).Microseconds()) / 1000.0
	return got, tr, nil
}

// Classifier names, as AskTrace.Classifier records them.
const (
	classifierRegex         = "regex"
	classifierEmbed         = "embed"
	classifierEmbedFallback = "embed-fallback-regex"
)

// embedRouter reports whether the experiment asks for the embedding
// router.
func (e *Experiment) embedRouter() bool {
	return e != nil && e.Classifier == "embed"
}

// classifyQuestion classifies question under the experiment's classifier
// and names the classifier that decided. With the router off it is
// ClassifyQuestion ("regex"). With it on it is the router ("embed"), and
// the trace of its decision; when the embedder is unavailable it warns
// once and falls back to ClassifyQuestion ("embed-fallback-regex").
// Ask now reads Experiment.router instead; this is kept as the reference
// the router parity tests (router_test.go) hold the router to.
func (e *Experiment) classifyQuestion(question string) (QuestionType, *EmbedClassifyTrace, string) {
	if !e.embedRouter() {
		return classifyWith(e.classifier(), question), nil, classifierRegex
	}
	got, tr, err := routerClassifier.classify(question)
	if err != nil {
		warn.Warnf("retrieval", "embedding question router unavailable (%v); using the regex classifier", err)
		return classifyWith(e.classifier(), question), nil, classifierEmbedFallback
	}
	return got, &tr, classifierEmbed
}

// classifyTrace is AskTrace.Classify for a decision classifyQuestion made:
// explainClassify for the regex, and for the router the list "embed" with
// the nearest exemplar as the match ("" list when it abstained).
// Ask now reads Experiment.router instead; this is kept as the reference
// the router parity tests (router_test.go) hold the router to.
func (e *Experiment) classifyTrace(question string, qt QuestionType, et *EmbedClassifyTrace) ClassifyTrace {
	if et == nil {
		return explainClassifyWith(e.classifier(), question)
	}
	ct := ClassifyTrace{Type: qt, PatternIndex: -1, Matched: et.BestExemplar}
	if et.Abstain == "" {
		ct.List = classifierEmbed
	}
	return ct
}

// embedTemporalHint is the temporal hint the router passes to Recall for a
// temporal question.
const embedTemporalHint = "embed:temporal"
