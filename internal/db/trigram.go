package db

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// trigramIndex is an in-memory inverted index of character trigrams over
// every fact's content, for RecallExperiment.TrigramWeight. It ranks facts
// by the query trigrams they contain, each weighted by its rarity in the
// store (BM25 idf, presence only, length-normalised by the fact's distinct
// trigram count), so a rare identifier fragment outweighs common letter
// runs. It finds partial identifiers, paths, and spelling or word-form
// variants that the word-level keyword index misses.
//
// It is built lazily on the first query and rebuilt when the store's fact
// count changes; it is an experiment, not a maintained index.
type trigramIndex struct {
	mu       sync.Mutex
	builtLen int
	ids      []types.FactID
	docLen   []float32
	avgLen   float64
	postings map[uint32][]uint32
	// BuildMs and Postings describe the last build (for measurement).
	BuildMs  float64
	Postings int
}

// trigram BM25 constants: the usual defaults.
const (
	trigramK1 = 1.2
	trigramB  = 0.75
	// trigramMaxDF skips trigrams present in more than this share of the
	// store: their idf is near zero, so they change no ranking, and their
	// posting lists are the bulk of the query cost.
	trigramMaxDF = 0.5
)

// trigramTrim are the characters stripped from both ends of a
// whitespace-separated token before its trigrams are taken: sentence
// punctuation and quoting, not the separators inside identifiers and paths.
const trigramTrim = "\"'`()[]{}<>,;:?!.*"

// trigramsOf returns the distinct byte trigrams of s's lowercased,
// whitespace-separated tokens (trimmed of trigramTrim), packed into uint32.
// Trigrams do not span tokens.
func trigramsOf(s string, into map[uint32]struct{}) map[uint32]struct{} {
	if into == nil {
		into = map[uint32]struct{}{}
	}
	for _, tok := range strings.FieldsFunc(s, unicode.IsSpace) {
		tok = strings.ToLower(strings.Trim(tok, trigramTrim))
		for i := 0; i+3 <= len(tok); i++ {
			into[uint32(tok[i])<<16|uint32(tok[i+1])<<8|uint32(tok[i+2])] = struct{}{}
		}
	}
	return into
}

// build indexes facts.
func (ti *trigramIndex) build(facts []types.Fact) {
	start := time.Now()
	ti.ids = make([]types.FactID, len(facts))
	ti.docLen = make([]float32, len(facts))
	ti.postings = map[uint32][]uint32{}
	seen := map[uint32]struct{}{}
	var total float64
	n := 0
	for i, f := range facts {
		ti.ids[i] = f.ID
		clear(seen)
		trigramsOf(f.Content, seen)
		for t := range seen {
			ti.postings[t] = append(ti.postings[t], uint32(i))
		}
		ti.docLen[i] = float32(len(seen))
		total += float64(len(seen))
		n += len(seen)
	}
	ti.avgLen = 1
	if len(facts) > 0 && total > 0 {
		ti.avgLen = total / float64(len(facts))
	}
	ti.builtLen = len(facts)
	ti.Postings = n
	ti.BuildMs = float64(time.Since(start).Microseconds()) / 1000
}

// query returns up to limit facts best first with their scores divided by
// the best score (so the top hit is 1), keeping only facts allowed admits
// (nil admits every fact). Facts sharing no counted trigram are left out.
func (ti *trigramIndex) query(q string, limit int, allowed map[types.FactID]bool) []types.ScoredFact {
	n := len(ti.ids)
	if n == 0 || limit <= 0 {
		return nil
	}
	scores := make([]float32, n)
	maxDF := int(trigramMaxDF * float64(n))
	for t := range trigramsOf(q, nil) {
		post := ti.postings[t]
		df := len(post)
		if df == 0 || df > maxDF {
			continue
		}
		idf := math.Log(1 + (float64(n)-float64(df)+0.5)/(float64(df)+0.5))
		for _, d := range post {
			norm := trigramK1 * (1 - trigramB + trigramB*float64(ti.docLen[d])/ti.avgLen)
			scores[d] += float32(idf * (trigramK1 + 1) / (1 + norm))
		}
	}
	type hit struct {
		i int
		s float32
	}
	var hits []hit
	for i, s := range scores {
		if s > 0 && (allowed == nil || allowed[ti.ids[i]]) {
			hits = append(hits, hit{i, s})
		}
	}
	sort.Slice(hits, func(a, b int) bool {
		if hits[a].s != hits[b].s {
			return hits[a].s > hits[b].s
		}
		return ti.ids[hits[a].i] < ti.ids[hits[b].i]
	})
	if len(hits) > limit {
		hits = hits[:limit]
	}
	out := make([]types.ScoredFact, len(hits))
	for k, h := range hits {
		out[k] = types.ScoredFact{FactID: ti.ids[h.i], Score: float64(h.s / hits[0].s)}
	}
	return out
}

// trigramCandidates runs the trigram index for query, building it first if
// the store's fact count changed since the last build. The window's time
// bounds, metadata filter and project scope are applied before the limit.
// queryMs is the time taken without the build.
func (db *MemoryDB) trigramCandidates(query string, limit, storeLen int, w store.TimeWindow) (res []types.ScoredFact, queryMs float64, err error) {
	db.trigrams.mu.Lock()
	defer db.trigrams.mu.Unlock()
	if db.trigrams.postings == nil || db.trigrams.builtLen != storeLen {
		facts, err := db.Store.All()
		if err != nil {
			return nil, 0, err
		}
		db.trigrams.build(facts)
		db.trigrams.builtLen = storeLen
	}
	start := time.Now()
	var allowed map[types.FactID]bool
	if !w.IsZero() || !w.Meta.IsZero() || w.Projects != nil {
		ids, err := db.Store.RecentIDs(w, 0)
		if err != nil {
			return nil, 0, err
		}
		allowed = make(map[types.FactID]bool, len(ids))
		for _, id := range ids {
			allowed[id] = true
		}
	}
	res = db.trigrams.query(query, limit, allowed)
	return res, float64(time.Since(start).Microseconds()) / 1000, nil
}

// TrigramIndexStats reports the trigram index's last build: facts indexed,
// posting entries, distinct trigrams, and build time in milliseconds (all
// zero before the first trigram recall). For measurement.
func (db *MemoryDB) TrigramIndexStats() (facts, postings, trigrams int, buildMs float64) {
	db.trigrams.mu.Lock()
	defer db.trigrams.mu.Unlock()
	return len(db.trigrams.ids), db.trigrams.Postings, len(db.trigrams.postings), db.trigrams.BuildMs
}
