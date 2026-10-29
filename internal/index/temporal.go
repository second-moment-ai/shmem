package index

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TemporalIndex maintains facts sorted by timestamp for temporal queries.
// Supports recency queries, range queries, and context expansion (grep -C style).
//
// Build is lazy for callers that participate in the lazy contract (the db
// package): BuildFrom is called on first query and runs behind a sync.Once.
// While IsBuilt() is false, callers should NOT call Add/Remove. Direct users
// of TemporalIndex (e.g. unit tests) can keep using Add/Rebuild as before;
// Rebuild also marks the index built.
type TemporalIndex struct {
	facts     []timedFact          // sorted by timestamp (when clean)
	positions map[types.FactID]int // fact_id -> position in sorted slice
	dirty     bool                 // whether facts need re-sorting
	sortMu    sync.Mutex           // serializes the lazy re-sort between concurrent readers

	built     atomic.Bool // true once BuildFrom (or Rebuild) has populated state
	buildOnce sync.Once   // ensures BuildFrom runs exactly once per index instance
	buildErr  error       // recorded by the single BuildFrom run
}

type timedFact struct {
	Timestamp time.Time
	FactID    types.FactID
}

// NewTemporalIndex creates a new empty TemporalIndex.
func NewTemporalIndex() *TemporalIndex {
	return &TemporalIndex{
		positions: make(map[types.FactID]int),
	}
}

// IsBuilt reports whether the index has been hydrated from a fact source.
// Used by the db package to decide whether to forward writes (Add/Remove)
// to the index or skip them (relying on the next BuildFrom to pick up the
// SQLite state).
func (t *TemporalIndex) IsBuilt() bool {
	return t.built.Load()
}

// TimestampSource is the minimal contract TemporalIndex needs to hydrate
// itself: (id, timestamp) pairs only. Kept separate from FactSource so the
// temporal index build never has to materialize full fact content — often
// megabytes of it across a large corpus — just to discard everything but the
// timestamp.
type TimestampSource interface {
	AllTimestamps() ([]types.FactID, []time.Time, error)
}

// BuildFrom hydrates the index from the given source. Safe to call from many
// goroutines; the build runs exactly once per index instance (sync.Once).
func (t *TemporalIndex) BuildFrom(src TimestampSource) error {
	t.buildOnce.Do(func() {
		ids, timestamps, err := src.AllTimestamps()
		if err != nil {
			t.buildErr = err
			return
		}
		tf := make([]timedFact, len(ids))
		for i := range ids {
			tf[i] = timedFact{Timestamp: timestamps[i], FactID: ids[i]}
		}
		t.setFacts(tf)
	})
	return t.buildErr
}

// Add adds a fact to the temporal index. Callers in the lazy-build contract
// (the db package) MUST gate this on IsBuilt(); otherwise the index will
// hold a partial view of the corpus.
func (t *TemporalIndex) Add(fact types.Fact) {
	t.facts = append(t.facts, timedFact{
		Timestamp: fact.Timestamp,
		FactID:    fact.ID,
	})
	t.dirty = true
}

// Remove removes a fact from the temporal index. Callers in the lazy-build
// contract should gate this on IsBuilt().
func (t *TemporalIndex) Remove(factID types.FactID) {
	filtered := t.facts[:0]
	for _, tf := range t.facts {
		if tf.FactID != factID {
			filtered = append(filtered, tf)
		}
	}
	t.facts = filtered
	t.dirty = true
}

// ensureSorted sorts the facts and rebuilds the position index if dirty.
//
// Readers run concurrently (the db package holds only its read lock), and
// any of them may be the one to find the index dirty after a write, so the
// sort itself is serialized. Add and Remove run under the db write lock,
// never alongside a reader.
func (t *TemporalIndex) ensureSorted() {
	t.sortMu.Lock()
	defer t.sortMu.Unlock()
	if !t.dirty {
		return
	}
	sort.Slice(t.facts, func(i, j int) bool {
		return t.facts[i].Timestamp.Before(t.facts[j].Timestamp)
	})
	t.positions = make(map[types.FactID]int, len(t.facts))
	for i, tf := range t.facts {
		t.positions[tf.FactID] = i
	}
	t.dirty = false
}

// Query returns the most recent facts with recency scores.
// The query string is not used for filtering -- this index returns
// recent facts regardless of content. Newer facts score higher.
func (t *TemporalIndex) Query(query string, limit int) []types.ScoredFact {
	return t.QueryWindow(limit, time.Time{}, time.Time{})
}

// QueryWindow is Query over only the facts timestamped within [since,
// before]; a zero bound is open. Recency scores are relative to the window.
func (t *TemporalIndex) QueryWindow(limit int, since, before time.Time) []types.ScoredFact {
	t.ensureSorted()
	lo, hi := 0, len(t.facts)
	if !since.IsZero() {
		lo = sort.Search(len(t.facts), func(i int) bool { return !t.facts[i].Timestamp.Before(since) })
	}
	if !before.IsZero() {
		hi = sort.Search(len(t.facts), func(i int) bool { return t.facts[i].Timestamp.After(before) })
	}
	if lo >= hi {
		return nil
	}
	inWindow := t.facts[lo:hi]

	n := len(inWindow)
	if limit <= 0 || limit > n {
		limit = n
	}

	// Take the most recent `limit` facts
	start := n - limit
	recent := inWindow[start:]

	results := make([]types.ScoredFact, len(recent))
	for i := range recent {
		// Reverse order: most recent first
		idx := len(recent) - 1 - i
		recencyScore := 1.0 - float64(i)/float64(max(len(recent), 1))
		results[i] = types.ScoredFact{
			FactID: recent[idx].FactID,
			Score:  recencyScore,
		}
	}
	return results
}

// GetContext returns facts around an anchor fact (grep -C style).
// Returns up to `window` facts before and `window` facts after the anchor,
// in chronological order. Returns nil if the anchor is not found.
func (t *TemporalIndex) GetContext(anchorID types.FactID, window int) []types.FactID {
	t.ensureSorted()
	pos, ok := t.positions[anchorID]
	if !ok {
		return nil
	}

	start := pos - window
	if start < 0 {
		start = 0
	}
	end := pos + window + 1
	if end > len(t.facts) {
		end = len(t.facts)
	}

	result := make([]types.FactID, 0, end-start)
	for _, tf := range t.facts[start:end] {
		result = append(result, tf.FactID)
	}
	return result
}

// Timestamp returns the indexed timestamp of a fact, and whether the fact is
// in the index.
func (t *TemporalIndex) Timestamp(factID types.FactID) (time.Time, bool) {
	t.ensureSorted()
	pos, ok := t.positions[factID]
	if !ok {
		return time.Time{}, false
	}
	return t.facts[pos].Timestamp, true
}

// Rebuild rebuilds the index from scratch with the given facts. Marks the
// index as built; subsequent Add/Remove calls will update state incrementally.
func (t *TemporalIndex) Rebuild(facts []types.Fact) {
	tf := make([]timedFact, len(facts))
	for i, f := range facts {
		tf[i] = timedFact{Timestamp: f.Timestamp, FactID: f.ID}
	}
	t.setFacts(tf)
}

// setFacts installs a freshly-built fact slice, sorts it, and marks the index
// built. Shared by Rebuild (full Fact objects) and BuildFrom (timestamp-only).
func (t *TemporalIndex) setFacts(tf []timedFact) {
	t.facts = tf
	t.dirty = true
	t.ensureSorted()
	t.built.Store(true)
}

// Len returns the number of indexed facts.
func (t *TemporalIndex) Len() int {
	return len(t.facts)
}

// Oldest returns the timestamp of the oldest fact, or zero time if empty.
func (t *TemporalIndex) Oldest() time.Time {
	t.ensureSorted()
	if len(t.facts) == 0 {
		return time.Time{}
	}
	return t.facts[0].Timestamp
}

// Newest returns the timestamp of the newest fact, or zero time if empty.
func (t *TemporalIndex) Newest() time.Time {
	t.ensureSorted()
	if len(t.facts) == 0 {
		return time.Time{}
	}
	return t.facts[len(t.facts)-1].Timestamp
}

func max(a, b int) int {
	if a > b {
		return a
	}
	return b
}
