package qa

import (
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Experiment selects opt-in retrieval variants for measurement (the no-model
// retrieval replay). A nil *Experiment, or a zero value, is production
// behaviour exactly: Ask returns the same facts in the same order. Nothing
// here reads the environment; the caller fills the struct.
type Experiment struct {
	// TimeFilter picks the relative-time pattern table:
	//
	//	"" or "default"  relTimePatterns, as in production.
	//	"narrow"         relTimePatternsNarrow (see below).
	//	"off"            no time window for any question.
	TimeFilter string `json:"time_filter,omitempty"`

	// WindowMinFacts, when > 0 and the question has a time window, backfills
	// a windowed recall that kept fewer than this many facts: the in-window
	// facts come first, then the unfiltered ranking, deduplicated, up to
	// the budget. 0 is production: the unfiltered recall runs only when the
	// windowed one returned nothing.
	WindowMinFacts int `json:"window_min_facts,omitempty"`

	// Neighbours adds the turns around the top-ranked facts after the
	// budget cut (expandNeighbours):
	//
	//	""         off (production).
	//	"time"     the facts adjacent in the store's global time order
	//	           (store.Neighbors), whatever their session.
	//	"session"  the turns of the same session (metadata session_id) whose
	//	           turn_idx is within NeighbourSpan of the anchor's.
	Neighbours string `json:"neighbours,omitempty"`
	// NeighbourTop is how many of the top facts are anchors (0 = 10).
	NeighbourTop int `json:"neighbour_top,omitempty"`
	// NeighbourSpan is how many facts before and after each anchor are
	// added (0 = 1).
	NeighbourSpan int `json:"neighbour_span,omitempty"`

	// SessionTurns, when set, replaces the "session" mode's metadata scan
	// of the store: it returns the ids of the facts with this session_id
	// and turn_idx, in store order. The scan has no index to use and costs
	// about 100 ms per anchor on a 200k-fact store; a caller that inserted
	// the facts itself (the replay) can build this map once instead. It
	// must agree with the store's metadata; nothing checks that.
	SessionTurns func(sessionID string, turnIdx int) []types.FactID `json:"-"`

	// The fields below pass through to every Recall Ask makes, as a
	// db.RecallExperiment (see there for the exact semantics).
	//
	// CandidateLimit (> 0) replaces the per-index candidate limit on the
	// capped path. NoRecency turns off the recency candidates. CappedPath
	// takes the capped path whatever the store's size (full-scan threshold
	// 0). DropTimeWords removes the words of time phrases (the temporal
	// hint patterns and this package's relative-time table) from the
	// keyword query; DropCommonFraction (> 0) removes tokens matching more
	// than that fraction of the store's facts. NoUserBoost scores
	// user-written keyword hits like any other; Fusion "rrf" fuses the
	// index rankings by reciprocal rank even without an embedding index.
	CandidateLimit     int     `json:"candidate_limit,omitempty"`
	NoRecency          bool    `json:"no_recency,omitempty"`
	CappedPath         bool    `json:"capped_path,omitempty"`
	DropTimeWords      bool    `json:"drop_time_words,omitempty"`
	DropCommonFraction float64 `json:"drop_common_fraction,omitempty"`
	NoUserBoost        bool    `json:"no_user_boost,omitempty"`
	Fusion             string  `json:"fusion,omitempty"`
}

// recall returns the db.RecallExperiment for e, or nil when none of its
// recall fields is set.
func (e *Experiment) recall() *db.RecallExperiment {
	if e == nil || (e.CandidateLimit <= 0 && !e.NoRecency && !e.CappedPath && !e.DropTimeWords && e.DropCommonFraction <= 0 &&
		!e.NoUserBoost && e.Fusion == "") {
		return nil
	}
	rx := &db.RecallExperiment{
		CandidateLimit:     e.CandidateLimit,
		NoRecency:          e.NoRecency,
		CappedPath:         e.CappedPath,
		DropTimeWords:      e.DropTimeWords,
		DropCommonFraction: e.DropCommonFraction,
		NoUserBoost:        e.NoUserBoost,
		Fusion:             e.Fusion,
	}
	if e.DropTimeWords {
		for _, p := range relTimePatterns {
			rx.TimeWordPatterns = append(rx.TimeWordPatterns, p.re)
		}
	}
	return rx
}

const (
	defaultNeighbourTop  = 10
	defaultNeighbourSpan = 1
)

// timePatterns returns the pattern table for the experiment's TimeFilter,
// or nil for "off".
func (e *Experiment) timePatterns() []timePattern {
	if e == nil {
		return relTimePatterns
	}
	switch e.TimeFilter {
	case "narrow":
		return relTimePatternsNarrow
	case "off":
		return nil
	default:
		return relTimePatterns
	}
}

func (e *Experiment) windowMinFacts() int {
	if e == nil {
		return 0
	}
	return e.WindowMinFacts
}

func (e *Experiment) sessionTurns() func(string, int) []types.FactID {
	if e == nil {
		return nil
	}
	return e.SessionTurns
}

func (e *Experiment) neighbours() (mode string, top, span int) {
	if e == nil || e.Neighbours == "" {
		return "", 0, 0
	}
	top, span = e.NeighbourTop, e.NeighbourSpan
	if top <= 0 {
		top = defaultNeighbourTop
	}
	if span <= 0 {
		span = defaultNeighbourSpan
	}
	return e.Neighbours, top, span
}

// relTimePatternsNarrow is relTimePatterns with the vaguest phrases removed
// and "in the last week" read as the last seven days. Index, pattern, and
// window (relative to now) in each table:
//
//	default                                    narrow
//	0  (in the) last N minutes  [-N min, now]  0  same
//	1  (in the) last N hours    [-N h, now]    1  same
//	2  (in the) last N days     [-N d, now]    2  same
//	3  (in the) last N weeks    [-7N d, now]   3  same
//	4  (in the) last|past hour  [-1 h, now]    4  same
//	5  today                    [-24 h, now]   -  removed (no window)
//	6  yesterday                [-48 h, -24 h] 5  same
//	-                                          6  in the last|past week [-7 d, now]  (new)
//	7  this|the past week       [-7 d, now]    7  same
//	8  last week                [-14 d, -7 d]  8  same, but "in the last week" now hits 6
//	9  this|the past month      [-30 d, now]   9  same
//	10 recently|just now|just   [-1 h, now]    -  removed (no window)
//	11 N minutes ago            [-(N+5) min, -(N-5) min]  10 same
//
// The first pattern in table order that matches anywhere in the question
// wins, as in the default table. "in the past week" already meant the last
// seven days (default 7); the new entry changes only "in the last week",
// which the default table reads as the week before last (default 8).
var relTimePatternsNarrow = func() []timePattern {
	var out []timePattern
	for _, p := range relTimePatterns {
		switch p.re {
		case reToday, reRecently:
			continue
		case reThisWeek:
			out = append(out, timePattern{reInTheLastWeek, func(_ []string) (time.Duration, time.Duration) {
				return 7 * 24 * time.Hour, 0
			}})
		}
		out = append(out, p)
	}
	return out
}()

var reInTheLastWeek = regexp.MustCompile(`(?i)\bin the (?:last|past) week\b`)

// expandNeighbours places the neighbours of each of the first top facts
// directly after it, and cuts the list back to its original length.
//
// Ported from an earlier experiment (SHMEM_QA_MECH=neighbors). For each
// anchor, in rank order: the neighbours before it (earliest first), then
// those after it, are appended right behind the anchor, skipping any fact
// already in the list (wherever it is; it is not moved) or rejected by keep.
// Anchors are only the original top facts, never added neighbours. Every
// insertion pushes the original facts below it down one place, and the
// final cut to len(facts) drops the lowest-ranked originals, so the list
// never grows past the budget the recall was cut to.
//
// mode "time" takes the span facts on each side in the store's global time
// order (store.Neighbors: ordered by timestamp, then insertion), with no
// session check. mode "session" takes the facts with the anchor's
// session_id whose turn_idx is within span of the anchor's (excluding the
// anchor's own turn_idx), ordered by turn_idx; an anchor without both
// metadata keys gets none. Without lookup, that is a metadata scan of the
// whole store per anchor (no index on session_id), fine for an experiment
// on small stores and slow on large ones; lookup (Experiment.SessionTurns)
// answers it from a map instead.
//
// Returns the new list and how many neighbours it added (before the cut).
func expandNeighbours(s *store.FactStore, facts []types.Fact, mode string, top, span int, keep func(types.Fact) bool, lookup func(string, int) []types.FactID) ([]types.Fact, int) {
	if len(facts) == 0 || top <= 0 || span <= 0 {
		return facts, 0
	}
	present := make(map[types.FactID]bool, len(facts))
	for _, f := range facts {
		present[f.ID] = true
	}
	out := make([]types.Fact, 0, len(facts)+top*2*span)
	added := 0
	for i, f := range facts {
		out = append(out, f)
		if i >= top {
			continue
		}
		var got []types.Fact
		switch mode {
		case "time":
			got = timeNeighbours(s, f, span, present)
		case "session":
			got = sessionNeighbours(s, f, span, lookup)
		}
		for _, n := range got {
			if present[n.ID] || (keep != nil && !keep(n)) {
				continue
			}
			present[n.ID] = true
			out = append(out, n)
			added++
		}
	}
	if len(out) > len(facts) {
		out = out[:len(facts)]
	}
	return out, added
}

// timeNeighbours returns the span facts before and after f in the store's
// time order, earliest first, skipping those already present.
func timeNeighbours(s *store.FactStore, f types.Fact, span int, present map[types.FactID]bool) []types.Fact {
	ids, err := s.Neighbors(f.ID, span)
	if err != nil || len(ids) == 0 {
		return nil
	}
	var fresh []types.FactID
	for _, id := range ids {
		if id != f.ID && !present[id] {
			fresh = append(fresh, id)
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	got, err := s.GetMany(fresh)
	if err != nil {
		return nil
	}
	return got
}

// sessionNeighbours returns the facts of f's session whose turn_idx is
// within span of f's, other than f's own turn, ordered by turn_idx.
func sessionNeighbours(s *store.FactStore, f types.Fact, span int, lookup func(string, int) []types.FactID) []types.Fact {
	sid := f.Metadata["session_id"]
	ti, err := strconv.Atoi(f.Metadata["turn_idx"])
	if sid == "" || err != nil {
		return nil
	}
	var turns []string
	var ids []types.FactID
	for d := -span; d <= span; d++ {
		if d != 0 && ti+d >= 0 {
			turns = append(turns, strconv.Itoa(ti+d))
			if lookup != nil {
				ids = append(ids, lookup(sid, ti+d)...)
			}
		}
	}
	if len(turns) == 0 {
		return nil
	}
	var got []types.Fact
	if lookup != nil {
		got, err = s.GetMany(ids)
	} else {
		got, err = s.AllMatchingMeta(types.MetaFilter{"session_id": {sid}, "turn_idx": turns})
	}
	if err != nil {
		return nil
	}
	turnOf := func(x types.Fact) int { n, _ := strconv.Atoi(x.Metadata["turn_idx"]); return n }
	sort.SliceStable(got, func(a, b int) bool { return turnOf(got[a]) < turnOf(got[b]) })
	return got
}

// mergeWindowFirst returns the windowed facts, then the unfiltered ones not
// already among them, in order.
func mergeWindowFirst(windowed, unfiltered []types.Fact) []types.Fact {
	seen := make(map[types.FactID]bool, len(windowed)+len(unfiltered))
	out := make([]types.Fact, 0, len(windowed)+len(unfiltered))
	for _, fs := range [][]types.Fact{windowed, unfiltered} {
		for _, f := range fs {
			if !seen[f.ID] {
				seen[f.ID] = true
				out = append(out, f)
			}
		}
	}
	return out
}
