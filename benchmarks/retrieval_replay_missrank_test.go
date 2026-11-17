package benchmarks

// Missed-evidence ranks for the pooled replay (REPLAY_MISS_RANKS=1).
//
// For each gold evidence turn a scored question did not get back, the
// served recall's keyword MATCH is run again against the pooled store with
// no limit, every match ranked by BM25 (lower is better, as in the store's
// keyword search), restricted to the served recall's time window when it
// had one. The record's miss_ranks then says, per missed turn:
//
//	matched      whether any of the turn's facts matched any query token
//	             (inside the window, when there is one); false also when
//	             the query had no tokens.
//	in_window    false when a fact of the turn matched but only outside
//	             the window.
//	rank         1 + the number of matches with a strictly better BM25 than
//	             the turn's best fact (ties do not count against it); 0 when
//	             not matched.
//	ties         other matches with exactly the same BM25.
//	matches      all matches (in the window).
//	above_own    matches ranked above it from the question's own
//	             conversation; above_other the rest, of which
//	             above_other_bench are from another benchmark.
//
// The question's own conversation: LoCoMo and BEAM, the question's
// conversation. LongMemEval, the question's own haystack sessions (every
// session its haystack lists, answer sessions included). A session that
// several questions list is stored once and counts as own for each of
// them; LongMemEval sessions outside the question's haystack count as
// other.
//
// This reads the store's SQLite file directly (read-only) and changes no
// retrieval.

import (
	"database/sql"
	"math"
	"sort"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/qa"
	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

type missRank struct {
	Turn            string `json:"turn"`
	Matched         bool   `json:"matched"`
	InWindow        bool   `json:"in_window"`
	Rank            int    `json:"rank"`
	Ties            int    `json:"ties"`
	Matches         int    `json:"matches"`
	AboveOwn        int    `json:"above_own"`
	AboveOther      int    `json:"above_other"`
	AboveOtherBench int    `json:"above_other_bench"`
	Windowed        bool   `json:"windowed,omitempty"`
}

// missRanker holds the pooled store's rowid maps for missRanks.
type missRanker struct {
	sql    *sql.DB
	origin []poolTurn // by rowid
	known  []bool
	tsMs   []int64
	rowOf  map[string]int64 // fact id -> rowid
	byTurn map[string][]int64
}

func newMissRanker(t *testing.T, s *pooledStore) *missRanker {
	t.Helper()
	conn, err := sql.Open("sqlite", "file:"+s.dir+"/facts/shmem.db?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	m := &missRanker{sql: conn, rowOf: map[string]int64{}, byTurn: map[string][]int64{}}
	var maxRow int64
	if err := conn.QueryRow(`SELECT max(rowid) FROM facts`).Scan(&maxRow); err != nil {
		t.Fatal(err)
	}
	m.origin = make([]poolTurn, maxRow+1)
	m.known = make([]bool, maxRow+1)
	m.tsMs = make([]int64, maxRow+1)
	rows, err := conn.Query(`SELECT rowid, id FROM facts`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var rid int64
		var id string
		if err := rows.Scan(&rid, &id); err != nil {
			t.Fatal(err)
		}
		m.rowOf[id] = rid
		if o, ok := s.origin[id]; ok {
			m.origin[rid], m.known[rid] = o, true
			k := o.bench + "\x00" + o.scope + "\x00" + o.key
			m.byTurn[k] = append(m.byTurn[k], rid)
		}
	}
	rows.Close()
	rows, err = conn.Query(`SELECT rid, ts_ms FROM fact_times`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var rid, ts int64
		if err := rows.Scan(&rid, &ts); err != nil {
			t.Fatal(err)
		}
		if rid >= 0 && rid <= maxRow {
			m.tsMs[rid] = ts
		}
	}
	rows.Close()
	return m
}

func (m *missRanker) close() { m.sql.Close() }

type ftsHit struct {
	rid   int64
	score float64
}

// ranks fills the missed-turn ranks of one question.
func (m *missRanker) ranks(t *testing.T, rec *replayRecord, scope string, own func(poolTurn) bool, served *db.RecallTrace) []missRank {
	t.Helper()
	got := map[string]bool{}
	for _, e := range rec.RetrievedEvidence {
		got[e] = true
	}
	var missed []string
	for _, e := range rec.EvidenceTurns {
		if !got[e] {
			missed = append(missed, e)
		}
	}
	if len(missed) == 0 {
		return nil
	}
	var match string
	lo, hi := int64(math.MinInt64), int64(math.MaxInt64)
	windowed := false
	if served != nil {
		if served.Keyword != nil {
			match = served.Keyword.Match
		}
		if !served.Since.IsZero() {
			lo, windowed = served.Since.UnixMilli()-1, true
		}
		if !served.Before.IsZero() {
			hi, windowed = served.Before.UnixMilli()+1, true
		}
	}
	var all []ftsHit
	if match != "" {
		rows, err := m.sql.Query(`SELECT rowid, bm25(facts_fts) FROM facts_fts WHERE facts_fts MATCH ?`, match)
		if err != nil {
			t.Fatalf("miss ranks: %v", err)
		}
		for rows.Next() {
			var h ftsHit
			if err := rows.Scan(&h.rid, &h.score); err != nil {
				t.Fatal(err)
			}
			all = append(all, h)
		}
		rows.Close()
	}
	scoreOf := map[int64]float64{}
	var hits []ftsHit
	for _, h := range all {
		scoreOf[h.rid] = h.score
		if ts := m.tsMs[h.rid]; ts >= lo && ts <= hi {
			hits = append(hits, h)
		}
	}
	sort.Slice(hits, func(i, j int) bool { return hits[i].score < hits[j].score })
	// Cumulative own / other-bench counts along the ranking.
	cumOwn := make([]int, len(hits)+1)
	cumOtherBench := make([]int, len(hits)+1)
	for i, h := range hits {
		cumOwn[i+1], cumOtherBench[i+1] = cumOwn[i], cumOtherBench[i]
		if m.known[h.rid] {
			o := m.origin[h.rid]
			if own(o) {
				cumOwn[i+1]++
			} else if o.bench != rec.Benchmark {
				cumOtherBench[i+1]++
			}
		} else {
			cumOtherBench[i+1]++
		}
	}
	var out []missRank
	for _, e := range missed {
		mr := missRank{Turn: e, Matches: len(hits), Windowed: windowed}
		best, found, outside := math.Inf(1), false, false
		for _, rid := range m.byTurn[rec.Benchmark+"\x00"+scope+"\x00"+e] {
			sc, ok := scoreOf[rid]
			if !ok {
				continue
			}
			if ts := m.tsMs[rid]; ts < lo || ts > hi {
				outside = true
				continue
			}
			if sc < best {
				best, found = sc, true
			}
		}
		if found {
			above := sort.Search(len(hits), func(i int) bool { return hits[i].score >= best })
			end := sort.Search(len(hits), func(i int) bool { return hits[i].score > best })
			mr.Matched, mr.InWindow = true, true
			mr.Rank = above + 1
			mr.Ties = end - above - 1
			mr.AboveOwn = cumOwn[above]
			mr.AboveOther = above - cumOwn[above]
			mr.AboveOtherBench = cumOtherBench[above]
		} else {
			mr.Matched = outside
		}
		out = append(out, mr)
	}
	return out
}

// servedTrace is the recall Ask served: the last one it ran.
func servedTrace(tr *qa.AskTrace) *db.RecallTrace {
	if tr == nil || len(tr.Recalls) == 0 {
		return nil
	}
	return tr.Recalls[len(tr.Recalls)-1].Trace
}
