package benchmarks

// Pooled retrieval replay: every benchmark question asked against one large
// store.
//
// TestRetrievalReplay builds one store per LongMemEval question or per
// LoCoMo/BEAM conversation. Those stores hold a few hundred facts, below the
// full-scan threshold, so every recall ranks the whole store and pads to the
// budget; the large-store path (a bounded candidate pool per index, recency
// candidates, temporal expansion over a crowded timeline) never runs, and the
// only distractors are the question's own haystack. The pooled replay puts
// the facts of several benchmarks into one store and asks each question
// against it, so that path runs and other conversations become distractors.
//
//	REPLAY_POOL=all|bench [REPLAY_BENCH=lme,locomo,beam] [REPLAY_POOL_DIR=dir] \
//	  [REPLAY_OUTPUT=out.jsonl] [REPLAY_LIMIT=N] [REPLAY_IDS=ids.txt] [REPLAY_TRACE=...] \
//	  LONGMEMEVAL_PATH=... LOCOMO_PATH=... BEAM_PATH=... \
//	  go test -tags sqlite_fts5 -run '^TestRetrievalReplayPooled$' -v -timeout 0 ./benchmarks/
//
// Environment (the rest as in TestRetrievalReplay):
//
//	REPLAY_POOL       all: one store with the facts of every benchmark in
//	                  REPLAY_BENCH. bench: one store per benchmark. Unset
//	                  skips the test.
//	REPLAY_BENCH      comma-separated benchmarks to pool and ask (default
//	                  lme,locomo,beam). Each needs its corpus path.
//	REPLAY_POOL_DIR   where built stores are cached (default
//	                  <os temp>/replay/pool). A store is reused when its key
//	                  matches; it is never rebuilt in place.
//	REPLAY_OUTPUT     default replay-pool-<mode>.jsonl in the OS temp dir.
//	REPLAY_PROVENANCE 1: each scored record also carries provenance (see
//	                  retrieval_replay_provenance_test.go).
//	REPLAY_MISS_RANKS 1: each scored record also carries miss_ranks, where
//	                  its missed gold turns sat among all keyword matches
//	                  (see retrieval_replay_missrank_test.go). Trace only.
//
// The experimental arms (REPLAY_TIME_FILTER, REPLAY_WINDOW_MIN_FACTS,
// REPLAY_NEIGHBOURS, REPLAY_NEIGHBOUR_TOP, REPLAY_NEIGHBOUR_SPAN) and
// SHMEM_QA_MAX_FACTS apply as in TestRetrievalReplay, and every record
// carries the same "arm" object. Session neighbours look up
// (session_id, turn_idx) in a map built from the pooled facts at load
// (qa.Experiment.SessionTurns) rather than scanning the store's metadata
// per anchor; REPLAY_SESSION_SCAN=1 keeps the scan. Both give the same
// facts in the same order.
//
// Store contents. LongMemEval: every haystack session of the corpus once,
// in corpus order, keyed by session id (a session listed by several
// questions, or twice by one, is stored once, from its first listing).
// LoCoMo and BEAM: every conversation, as in the per-store replay. Each fact
// has the content, timestamp and metadata it has in the per-store replay,
// except that a BEAM session_id ("batch-<n>", repeated in every
// conversation) becomes "<conversation_id>/batch-<n>", with the original in
// orig_session_id. LoCoMo facts carry session_id "c<conversation>-s<session>"
// as in the per-store replay. A session_id belongs to one benchmark
// conversation; the build fails if two share one.
//
// Fact ids: LoCoMo and BEAM facts have the same name-based id as in the
// per-store replay; LongMemEval facts use the empty scope, since a session
// is no longer one question's.
//
// Turn keys. Within a question's own conversation (LoCoMo, BEAM) or among
// LongMemEval turns for a LongMemEval question, returned_turns uses the
// per-store key, so gold labels and the scorer are unchanged. A fact from
// anywhere else is written "<benchmark>/<scope>/<key>" (LongMemEval:
// "lme/<session_id>:<turn>"), which matches no gold label.
//
// Gold: LongMemEval the has_answer turns of the question's own answer
// sessions, read from the question's own copy of them; LoCoMo and BEAM as
// in the per-store replay. "now" as in the per-store replay.
//
// Each record carries pool (the mode) and pool_path, which says how the
// large-store path shaped the served recall: recency candidates, expansion
// neighbours, and how many returned facts came from elsewhere in the pool.

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
	"github.com/second-moment-ai/shmem/internal/types"
)

// pooledLayoutVersion is part of the cache key. Bump it when the way facts
// are laid out in a pooled store changes in a way the fact hash would not
// see (insert batching, store options).
const pooledLayoutVersion = "pooled-v1"

// pooledRecord is a replay record plus the pooled-mode fields.
type pooledRecord struct {
	replayRecord
	Pool     string          `json:"pool"`
	PoolPath *pooledPathInfo `json:"pool_path,omitempty"`
	// MissRanks is set with REPLAY_MISS_RANKS=1: where each missed gold
	// turn sat among all keyword matches (retrieval_replay_missrank_test.go).
	MissRanks []missRank `json:"miss_ranks,omitempty"`
	// Provenance is set with REPLAY_PROVENANCE=1: where each returned fact
	// and each ranked gold fact got its place in the served recall
	// (retrieval_replay_provenance_test.go).
	Provenance []factProv `json:"provenance,omitempty"`
}

// pooledPathInfo describes the served recall on the large-store path.
type pooledPathInfo struct {
	// RecencyTotal is how many recency candidates the served recall took
	// (0 when the recency index did not contribute).
	RecencyTotal int `json:"recency_total"`
	// ReturnedRecencyOnly counts returned facts that were recency
	// candidates and not keyword hits; ReturnedExpansion counts returned
	// facts that temporal expansion added.
	ReturnedRecencyOnly int `json:"returned_recency_only"`
	ReturnedExpansion   int `json:"returned_expansion"`
	// ReturnedForeign counts returned facts from outside the question's own
	// conversation (LongMemEval: from another benchmark), by benchmark.
	ReturnedForeign      int            `json:"returned_foreign"`
	ReturnedForeignBench map[string]int `json:"returned_foreign_bench,omitempty"`
	// AskMs is the wall time of the whole Ask call.
	AskMs float64 `json:"ask_ms"`
}

// poolTurn is where one pooled fact came from.
type poolTurn struct {
	bench, scope, key string
}

// global is the turn's key outside its own conversation.
func (p poolTurn) global() string {
	if p.scope == "" {
		return p.bench + "/" + p.key
	}
	return p.bench + "/" + p.scope + "/" + p.key
}

// pooledStore is an opened pooled store and where each of its facts came
// from.
type pooledStore struct {
	db        *db.MemoryDB
	dir       string
	name      string
	facts     int
	buildMs   float64
	sizeBytes int64
	cached    bool
	origin    map[string]poolTurn        // fact id -> origin
	turns     map[string]map[string]bool // bench+"\x00"+scope -> turn keys
	// sessionTurns is session_id+"\x00"+turn_idx -> fact ids, in insert
	// order, for qa.Experiment.SessionTurns.
	sessionTurns map[string][]types.FactID
}

// lookupSessionTurn answers qa.Experiment.SessionTurns from the map built
// at load.
func (s *pooledStore) lookupSessionTurn(sid string, turn int) []types.FactID {
	return s.sessionTurns[sid+"\x00"+strconv.Itoa(turn)]
}

func (s *pooledStore) hasTurn(bench, scope, key string) bool {
	return s.turns[bench+"\x00"+scope][key]
}

// display is a fact's turn key as seen by a question of (bench, scope).
func (s *pooledStore) display(id, bench, scope string) (string, poolTurn, bool) {
	o, ok := s.origin[id]
	if !ok {
		return "?" + id, o, false
	}
	if o.bench == bench && o.scope == scope {
		return o.key, o, true
	}
	return o.global(), o, true
}

// pooledQuestion is one question to ask, with everything but the store.
type pooledQuestion struct {
	rec   replayRecord
	scope string
	now   time.Time
	// resolve fills rec.EvidenceTurns and flags once the store is known.
	resolve func(s *pooledStore, rec *replayRecord)
	// own reports whether a pooled fact is from the question's own
	// conversation (nil: same benchmark and scope).
	own func(o poolTurn) bool
}

// pooledBench is one benchmark's facts and questions.
type pooledBench struct {
	name      string
	digest    string
	facts     []types.Fact
	origins   []poolTurn
	questions []pooledQuestion
	notes     []string
}

func TestRetrievalReplayPooled(t *testing.T) {
	mode := os.Getenv("REPLAY_POOL")
	if mode == "" {
		t.Skip("set REPLAY_POOL=all|bench to run the pooled retrieval replay")
	}
	if mode != "all" && mode != "bench" {
		t.Fatalf("REPLAY_POOL=%q: want all or bench", mode)
	}
	benches := []string{"lme", "locomo", "beam"}
	if v := os.Getenv("REPLAY_BENCH"); v != "" {
		benches = nil
		for _, b := range strings.Split(v, ",") {
			b = strings.TrimSpace(b)
			switch b {
			case "lme", "locomo", "beam":
				benches = append(benches, b)
			default:
				t.Fatalf("REPLAY_BENCH=%q: want a comma-separated list of lme, locomo, beam", v)
			}
		}
	}
	poolDir := os.Getenv("REPLAY_POOL_DIR")
	if poolDir == "" {
		poolDir = filepath.Join(os.TempDir(), "replay", "pool")
	}
	outPath := os.Getenv("REPLAY_OUTPUT")
	if outPath == "" {
		outPath = filepath.Join(os.TempDir(), "replay-pool-"+mode+".jsonl")
	}

	start := time.Now()
	var loaded []*pooledBench
	for _, b := range benches {
		var pb *pooledBench
		switch b {
		case "lme":
			pb = pooledLongMemEval(t)
		case "locomo":
			pb = pooledLoCoMo(t)
		case "beam":
			pb = pooledBEAM(t)
		}
		t.Logf("%s: %d facts, %d questions", b, len(pb.facts), len(pb.questions))
		for _, n := range pb.notes {
			t.Logf("%s: %s", b, n)
		}
		loaded = append(loaded, pb)
	}
	t.Logf("loaded inputs in %.1fs", time.Since(start).Seconds())

	// Group benchmarks into stores.
	var groups [][]*pooledBench
	if mode == "all" {
		groups = [][]*pooledBench{loaded}
	} else {
		for _, pb := range loaded {
			groups = append(groups, []*pooledBench{pb})
		}
	}

	out, err := os.Create(outPath)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	enc := json.NewEncoder(out)

	sel := newReplaySelector(t)
	run := &replayRun{sel: sel, traceMode: replayTraceMode(t)}
	run.exp, run.arm = replayExperiment(t)
	t.Logf("arm %+v", run.arm)
	wantMissRanks := os.Getenv("REPLAY_MISS_RANKS") == "1"
	if wantMissRanks && run.traceMode == "off" {
		t.Fatal("REPLAY_MISS_RANKS=1 needs REPLAY_TRACE=summary or full")
	}
	wantProv := os.Getenv("REPLAY_PROVENANCE") == "1"
	if wantProv && run.traceMode == "off" {
		t.Fatal("REPLAY_PROVENANCE=1 needs REPLAY_TRACE=summary or full")
	}
	var recs []replayRecord
	var prs []pooledRecord
	for _, g := range groups {
		s := openPooledStore(t, poolDir, mode, g)
		// Session neighbours: answer the (session_id, turn_idx) lookup from
		// the map built at load, not a metadata scan of the store per anchor
		// (REPLAY_SESSION_SCAN=1 keeps the scan, for timing it).
		exp := run.exp
		if exp != nil && exp.Neighbours == "session" && os.Getenv("REPLAY_SESSION_SCAN") != "1" {
			e := *exp
			e.SessionTurns = s.lookupSessionTurn
			exp = &e
		}
		var ranker *missRanker
		if wantMissRanks {
			ranker = newMissRanker(t, s)
		}
		run.stores++
		run.buildMs += s.buildMs
		for _, pb := range g {
			for _, q := range pb.questions {
				if !sel.want(q.rec.QuestionID) {
					continue
				}
				pr := pooledRecord{replayRecord: q.rec, Pool: mode}
				q.resolve(s, &pr.replayRecord)
				tr := pooledAsk(t, run, exp, s, &pr, q.scope, q.now)
				if ranker != nil && pr.Scored {
					own := q.own
					if own == nil {
						bench, scope := pr.Benchmark, q.scope
						own = func(o poolTurn) bool { return o.bench == bench && o.scope == scope }
					}
					pr.MissRanks = ranker.ranks(t, &pr.replayRecord, q.scope, own, servedTrace(tr))
				}
				if wantProv && pr.Scored {
					pr.Provenance = provenance(s, servedTrace(tr), &pr.replayRecord, q.scope)
				}
				if err := enc.Encode(pr); err != nil {
					t.Fatal(err)
				}
				recs = append(recs, pr.replayRecord)
				prs = append(prs, pr)
			}
		}
		if ranker != nil {
			ranker.close()
		}
		s.db.Close()
	}
	reportReplay(t, recs, run, time.Since(start))
	reportPooledPath(t, prs)
	t.Logf("wrote %d records to %s", len(recs), outPath)
}

// pooledAsk runs Ask's retrieval for one question against the pooled store.
// It mirrors replayAsk, with turn keys seen from the question's own scope.
func pooledAsk(t *testing.T, run *replayRun, exp *qa.Experiment, s *pooledStore, pr *pooledRecord, scope string, now time.Time) *qa.AskTrace {
	t.Helper()
	rec := &pr.replayRecord
	p, err := qa.NewPipeline(s.db, replayReader{llm.NewMockLLM()})
	if err != nil {
		t.Fatalf("pipeline: %v", err)
	}
	opts := replayAskOptions(now, run.traceMode, exp)
	rec.Arm = run.arm
	askStart := time.Now()
	res, err := p.Ask(rec.Question, 0, nil, opts)
	askMs := float64(time.Since(askStart).Microseconds()) / 1000.0
	if err != nil {
		rec.Error = err.Error()
	}
	rec.Now = now.Format(time.RFC3339)
	rec.RegexType = string(res.QuestionType)
	rec.FactsConsulted = res.FactsConsulted
	rec.FactsDropped = res.FactsDropped
	rec.FactsExcerpted = res.FactsExcerpted
	rec.RetrievalMs = res.RetrievalMs
	rec.StoreFacts = s.facts
	rec.StoreBuildMs = s.buildMs
	rec.FactIDs = append([]string{}, res.FactIDs...)
	rec.ReturnedTurns = []string{}
	info := &pooledPathInfo{AskMs: askMs, ReturnedForeignBench: map[string]int{}}
	got := map[string]bool{}
	for _, id := range res.FactIDs {
		key, o, ok := s.display(id, rec.Benchmark, scope)
		rec.ReturnedTurns = append(rec.ReturnedTurns, key)
		got[key] = true
		if ok && (o.bench != rec.Benchmark || o.scope != scope) {
			info.ReturnedForeign++
			info.ReturnedForeignBench[o.bench]++
		}
	}
	rec.RetrievedEvidence = []string{}
	for _, e := range rec.EvidenceTurns {
		if got[e] {
			rec.RetrievedEvidence = append(rec.RetrievedEvidence, e)
		}
	}

	if tr := opts.Trace; tr != nil && run.traceMode != "off" {
		// The summary needs turn keys only for the facts the trace lists.
		turnOf := map[string]string{}
		add := func(id string) {
			if _, ok := turnOf[id]; !ok {
				turnOf[id], _, _ = s.display(id, rec.Benchmark, scope)
			}
		}
		for _, id := range res.FactIDs {
			add(id)
		}
		for _, r := range tr.Recalls {
			if r.Trace != nil {
				for _, it := range r.Trace.Final.Items {
					add(string(it.ID))
				}
			}
		}
		rec.replayTraceSummary = summarizeReplayTrace(tr, turnOf, rec.FactIDs, rec.EvidenceTurns)
		if run.traceMode == "full" {
			rec.Trace = tr
		}
		if n := len(tr.Recalls); n > 0 && tr.Recalls[n-1].Trace != nil {
			pooledPathFromTrace(info, tr.Recalls[n-1].Trace, res.FactIDs)
		}
	}
	pr.PoolPath = info

	if rec.Flags.Excluded == "" && len(rec.EvidenceTurns) == 0 {
		rec.Flags.NoEvidence = true
		rec.Flags.Excluded = "no_evidence"
	}
	rec.Scored = rec.Flags.Excluded == ""
	return opts.Trace
}

// pooledPathFromTrace fills the recency and expansion counts from the
// served recall's trace.
func pooledPathFromTrace(info *pooledPathInfo, rt *db.RecallTrace, returned []string) {
	kw := map[types.FactID]bool{}
	if rt.Keyword != nil {
		for _, h := range rt.Keyword.Hits {
			kw[h.ID] = true
		}
	}
	rec := map[types.FactID]bool{}
	if rt.Recency != nil {
		info.RecencyTotal = rt.Recency.Total
		for _, it := range rt.Recency.Items {
			rec[it.ID] = true
		}
	}
	exp := map[types.FactID]bool{}
	if rt.Expansion != nil {
		for _, n := range rt.Expansion.Neighbours {
			if !n.AlreadyRanked && !n.Missing {
				exp[n.ID] = true
			}
		}
	}
	for _, id := range returned {
		fid := types.FactID(id)
		switch {
		case exp[fid]:
			info.ReturnedExpansion++
		case rec[fid] && !kw[fid]:
			info.ReturnedRecencyOnly++
		}
	}
}

// reportPooledPath logs, per benchmark, how often the large-store path's
// mechanisms ran and the per-question Ask time.
func reportPooledPath(t *testing.T, prs []pooledRecord) {
	type agg struct {
		n, fullScan, hint, recency, recencyRet, expNew, expRet, foreign int
		kw, ms                                                          []float64
	}
	by := map[string]*agg{}
	var order []string
	for _, pr := range prs {
		a := by[pr.Benchmark]
		if a == nil {
			a = &agg{}
			by[pr.Benchmark] = a
			order = append(order, pr.Benchmark)
		}
		a.n++
		if pi := pr.PoolPath; pi != nil {
			a.ms = append(a.ms, pi.AskMs)
			if pi.RecencyTotal > 0 {
				a.recency++
			}
			if pi.ReturnedRecencyOnly > 0 {
				a.recencyRet++
			}
			if pi.ReturnedExpansion > 0 {
				a.expRet++
			}
			if pi.ReturnedForeign > 0 {
				a.foreign++
			}
		}
		if pr.replayTraceSummary == nil || len(pr.Recalls) == 0 {
			continue
		}
		served := pr.Recalls[len(pr.Recalls)-1]
		if served.FullScan {
			a.fullScan++
		}
		if served.TemporalHint != "" {
			a.hint++
		}
		if served.ExpansionNew > 0 {
			a.expNew++
		}
		a.kw = append(a.kw, float64(served.KeywordTotal))
	}
	for _, b := range order {
		a := by[b]
		t.Logf("pool %s: %d questions; served recall full_scan %d; temporal_hint %d; recency candidates %d (a recency-only fact returned %d); expansion_new>0 %d (an expansion fact returned %d); a foreign fact returned %d",
			b, a.n, a.fullScan, a.hint, a.recency, a.recencyRet, a.expNew, a.expRet, a.foreign)
		t.Logf("pool %s: keyword_total p50 %.0f p95 %.0f max %.0f; ask ms mean %.1f p50 %.1f p95 %.1f max %.1f",
			b, pct(a.kw, 50), pct(a.kw, 95), pct(a.kw, 100), mean(a.ms), pct(a.ms, 50), pct(a.ms, 95), pct(a.ms, 100))
	}
}

func pct(xs []float64, p float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := append([]float64{}, xs...)
	sort.Float64s(s)
	i := int(p/100*float64(len(s)-1) + 0.5)
	return s[i]
}

func mean(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	var sum float64
	for _, x := range xs {
		sum += x
	}
	return sum / float64(len(xs))
}

// --- building and caching ---

// pooledManifest is written next to a cached store.
type pooledManifest struct {
	Key        string            `json:"key"`
	Layout     string            `json:"layout"`
	Benchmarks []string          `json:"benchmarks"`
	Inputs     map[string]string `json:"inputs"` // benchmark -> input sha256
	FactsHash  string            `json:"facts_hash"`
	Facts      int               `json:"facts"`
	BuildMs    float64           `json:"build_ms"`
	SizeBytes  int64             `json:"size_bytes"`
	Built      string            `json:"built"`
}

// openPooledStore assigns every fact its id, then opens the cached store
// for these facts or builds it.
func openPooledStore(t *testing.T, poolDir, mode string, group []*pooledBench) *pooledStore {
	t.Helper()
	s := &pooledStore{origin: map[string]poolTurn{}, turns: map[string]map[string]bool{}, sessionTurns: map[string][]types.FactID{}}
	var facts []types.Fact
	var names []string
	inputs := map[string]string{}
	dups := 0
	sessionOwner := map[string]string{} // session_id -> bench+"\x00"+scope
	for _, pb := range group {
		names = append(names, pb.name)
		inputs[pb.name] = pb.digest
		seen := map[string]int{}
		for i := range pb.facts {
			o := pb.origins[i]
			sk := o.bench + "\x00" + o.scope
			idKey := o.key
			if n := seen[sk+"\x00"+o.key]; n > 0 {
				idKey = fmt.Sprintf("%s#%d", o.key, n)
				dups++
			}
			seen[sk+"\x00"+o.key]++
			pb.facts[i].ID = replayFactID(o.bench, o.scope, idKey)
			if _, clash := s.origin[string(pb.facts[i].ID)]; clash {
				t.Fatalf("fact id clash for %s", o.global())
			}
			s.origin[string(pb.facts[i].ID)] = o
			if sid := pb.facts[i].Metadata["session_id"]; sid != "" {
				if prev, ok := sessionOwner[sid]; ok && prev != sk {
					t.Fatalf("session_id %q is used by %q and %q", sid, prev, sk)
				}
				sessionOwner[sid] = sk
				if ti := pb.facts[i].Metadata["turn_idx"]; ti != "" {
					k := sid + "\x00" + ti
					s.sessionTurns[k] = append(s.sessionTurns[k], pb.facts[i].ID)
				}
			}
			if s.turns[sk] == nil {
				s.turns[sk] = map[string]bool{}
			}
			s.turns[sk][o.key] = true
		}
		facts = append(facts, pb.facts...)
	}
	if dups > 0 {
		t.Logf("pooled store: %d facts repeat a turn key within their conversation", dups)
	}

	h := sha256.New()
	h.Write([]byte(pooledLayoutVersion))
	for _, n := range names {
		h.Write([]byte("\x00" + n + "\x00" + inputs[n]))
	}
	factsHash := hashFacts(facts)
	h.Write([]byte("\x00" + factsHash))
	key := hex.EncodeToString(h.Sum(nil))[:16]
	s.name = strings.Join(names, "+") + "-" + key
	s.dir = filepath.Join(poolDir, s.name)

	man, err := readPooledManifest(s.dir)
	switch {
	case err == nil && man.Key == key && man.Facts == len(facts):
		s.cached = true
		s.buildMs = man.BuildMs
	case err == nil:
		t.Fatalf("pooled store %s has manifest key %s / %d facts, want %s / %d; remove it to rebuild", s.dir, man.Key, man.Facts, key, len(facts))
	case !os.IsNotExist(err):
		t.Fatalf("pooled store %s: %v", s.dir, err)
	default:
		buildPooledStore(t, s, poolDir, key, names, inputs, factsHash, facts)
	}

	openStart := time.Now()
	s.db, err = db.NewMemoryDB(s.dir, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		t.Fatalf("open pooled store %s: %v", s.dir, err)
	}
	s.facts, _ = s.db.Len()
	if s.facts != len(facts) {
		t.Fatalf("pooled store %s holds %d facts, want %d", s.dir, s.facts, len(facts))
	}
	s.sizeBytes = dirSize(s.dir)
	t.Logf("pooled store %s (%s): %d facts, %.1f MB on disk, built in %.1fs, %s, opened in %.0fms",
		s.name, mode, s.facts, float64(s.sizeBytes)/1e6, s.buildMs/1000,
		map[bool]string{true: "reused from cache", false: "built now"}[s.cached],
		float64(time.Since(openStart).Microseconds())/1000)
	return s
}

// buildPooledStore inserts the facts into a scratch directory beside the
// cache entry and renames it into place once complete.
func buildPooledStore(t *testing.T, s *pooledStore, poolDir, key string, names []string, inputs map[string]string, factsHash string, facts []types.Fact) {
	t.Helper()
	if err := os.MkdirAll(poolDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.MkdirTemp(poolDir, ".building-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(tmp)
	start := time.Now()
	mdb, err := db.NewMemoryDB(tmp, llm.NewMockLLM(), benchMemoryConfig())
	if err != nil {
		t.Fatalf("create pooled store: %v", err)
	}
	const batch = 5000
	for i := 0; i < len(facts); i += batch {
		if _, err := mdb.InsertBatch(facts[i:min(i+batch, len(facts))]); err != nil {
			t.Fatalf("insert pooled store: %v", err)
		}
	}
	if err := mdb.Close(); err != nil {
		t.Fatalf("close pooled store: %v", err)
	}
	s.buildMs = float64(time.Since(start).Microseconds()) / 1000.0
	man := pooledManifest{
		Key: key, Layout: pooledLayoutVersion, Benchmarks: names, Inputs: inputs,
		FactsHash: factsHash, Facts: len(facts), BuildMs: s.buildMs,
		SizeBytes: dirSize(tmp), Built: time.Now().UTC().Format(time.RFC3339),
	}
	b, _ := json.MarshalIndent(man, "", "  ")
	if err := os.WriteFile(filepath.Join(tmp, "pool-manifest.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, s.dir); err != nil {
		t.Fatalf("move pooled store into place: %v", err)
	}
}

func readPooledManifest(dir string) (pooledManifest, error) {
	var m pooledManifest
	b, err := os.ReadFile(filepath.Join(dir, "pool-manifest.json"))
	if err != nil {
		return m, err
	}
	return m, json.Unmarshal(b, &m)
}

// hashFacts hashes everything about the facts that reaches the store, in
// insert order.
func hashFacts(facts []types.Fact) string {
	h := sha256.New()
	var buf [8]byte
	str := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	for _, f := range facts {
		str(string(f.ID))
		str(f.Content)
		str(string(f.Source))
		str(f.Project)
		binary.LittleEndian.PutUint64(buf[:], uint64(f.Timestamp.UnixNano()))
		h.Write(buf[:])
		keys := make([]string, 0, len(f.Metadata))
		for k := range f.Metadata {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			str(k)
			str(f.Metadata[k])
		}
		str("\x00end")
	}
	return hex.EncodeToString(h.Sum(nil))
}

func dirSize(dir string) int64 {
	var n int64
	filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			if fi, err := d.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// --- per-benchmark loading ---

func pooledLongMemEval(t *testing.T) *pooledBench {
	t.Helper()
	items := loadLongMemEval(t)
	pb := &pooledBench{name: "lme", digest: loadedCorpus.Digest}

	// First listing of each session, as stored.
	type stored struct {
		date  string
		turns []string
	}
	first := map[string]stored{}
	var listings, repeats, differ, dateDiffer int
	for _, item := range items {
		for i, sid := range item.HaystackSessionIDs {
			if i >= len(item.HaystackSessions) || i >= len(item.HaystackDates) {
				break
			}
			listings++
			sess := item.HaystackSessions[i]
			turns := make([]string, len(sess))
			for ti, turn := range sess {
				turns[ti] = fmt.Sprintf("[%s] %s", turn.Role, turn.Content)
			}
			if prev, ok := first[sid]; ok {
				repeats++
				if !equalStrings(prev.turns, turns) {
					differ++
				}
				if prev.date != item.HaystackDates[i] {
					dateDiffer++
				}
				continue
			}
			first[sid] = stored{date: item.HaystackDates[i], turns: turns}
			ts := parseLMEDate(item.HaystackDates[i])
			for ti, turn := range sess {
				source := types.SourceUser
				if turn.Role == "assistant" {
					source = types.SourceLLM
				}
				pb.facts = append(pb.facts, types.Fact{
					Content:   turns[ti],
					Source:    source,
					Timestamp: ts,
					Metadata: map[string]string{
						"session_id": sid,
						"turn_idx":   fmt.Sprintf("%d", ti),
					},
				})
				pb.origins = append(pb.origins, poolTurn{bench: "lme", key: fmt.Sprintf("%s:%d", sid, ti)})
			}
		}
	}
	pb.notes = append(pb.notes, fmt.Sprintf("%d session listings, %d unique sessions stored, %d repeat listings skipped (%d with different turns, %d with a different date)",
		listings, len(first), repeats, differ, dateDiffer))

	var evidenceDiffers int
	for _, item := range items {
		item := item
		rec := replayRecord{
			Benchmark:        "lme",
			QuestionID:       item.QuestionID,
			Question:         item.Question,
			QuestionType:     item.QuestionType,
			EvidenceTurns:    []string{},
			EvidenceSessions: item.AnswerSessionIDs,
		}
		if strings.HasSuffix(item.QuestionID, "_abs") {
			rec.Flags.Abstention = true
			rec.Flags.Excluded = "abstention"
		}
		answer := map[string]bool{}
		for _, sid := range item.AnswerSessionIDs {
			answer[sid] = true
		}
		haystack := map[string]bool{}
		for _, sid := range item.HaystackSessionIDs {
			haystack[sid] = true
		}
		// The per-store replay takes has_answer turns from every haystack
		// session; count questions where that differs from answer sessions
		// only.
		var all, own int
		for si, sess := range item.HaystackSessions {
			if si >= len(item.HaystackSessionIDs) {
				break
			}
			for _, turn := range sess {
				if turn.HasAnswer {
					all++
					if answer[item.HaystackSessionIDs[si]] {
						own++
					}
				}
			}
		}
		if all != own {
			evidenceDiffers++
		}
		pb.questions = append(pb.questions, pooledQuestion{
			rec: rec,
			now: parseLMEDate(item.QuestionDate),
			// Own conversation: the question's haystack sessions. A fact's
			// key is "<session_id>:<turn>"; split at the last colon.
			own: func(o poolTurn) bool {
				if o.bench != "lme" {
					return false
				}
				i := strings.LastIndexByte(o.key, ':')
				return i > 0 && haystack[o.key[:i]]
			},
			resolve: func(s *pooledStore, rec *replayRecord) {
				seen := map[string]bool{}
				for si, sess := range item.HaystackSessions {
					if si >= len(item.HaystackSessionIDs) {
						break
					}
					sid := item.HaystackSessionIDs[si]
					if !answer[sid] {
						continue
					}
					for ti, turn := range sess {
						if !turn.HasAnswer {
							continue
						}
						key := fmt.Sprintf("%s:%d", sid, ti)
						if seen[key] {
							continue
						}
						seen[key] = true
						if s.hasTurn("lme", "", key) {
							rec.EvidenceTurns = append(rec.EvidenceTurns, key)
						} else {
							rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, key)
						}
					}
				}
			},
		})
	}
	pb.notes = append(pb.notes, fmt.Sprintf("%d questions have has_answer turns outside their answer sessions (left out of gold)", evidenceDiffers))
	return pb
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func pooledLoCoMo(t *testing.T) *pooledBench {
	t.Helper()
	path := os.Getenv("LOCOMO_PATH")
	if path == "" {
		t.Fatal("set LOCOMO_PATH to locomo10.json")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read LoCoMo: %v", err)
	}
	var dataset locomoDataset
	if err := json.Unmarshal(data, &dataset); err != nil {
		t.Fatalf("parse LoCoMo: %v", err)
	}
	sum := sha256.Sum256(data)
	pb := &pooledBench{name: "locomo", digest: hex.EncodeToString(sum[:])}
	t.Logf("LoCoMo: %s sha256 %s, %d conversations", filepath.Base(path), pb.digest, len(dataset))

	for ci, conv := range dataset {
		scope := fmt.Sprintf("c%d", ci)
		captioned := locomoCaptionedTurns(conv.Conversation)
		facts := loadLocomoFacts(conv.Conversation, ci, "")
		setLocomoSessionIDs(facts, ci)
		var latest time.Time
		for _, f := range facts {
			if f.Timestamp.After(latest) {
				latest = f.Timestamp
			}
			pb.origins = append(pb.origins, poolTurn{bench: "locomo", scope: scope, key: normalizeLocomoDiaID(f.Metadata["dia_id"])})
		}
		pb.facts = append(pb.facts, facts...)
		for qi, q := range conv.QA {
			q := q
			rec := replayRecord{
				Benchmark:      "locomo",
				QuestionID:     fmt.Sprintf("c%d-q%d", ci, qi),
				ConversationID: scope,
				Question:       q.Question,
				QuestionType:   locomoCategoryNames[q.Category],
				EvidenceTurns:  []string{},
			}
			if q.Category == 5 {
				rec.Flags.Adversarial = true
				rec.Flags.Excluded = "adversarial"
			}
			pb.questions = append(pb.questions, pooledQuestion{
				rec: rec, scope: scope, now: latest,
				resolve: func(s *pooledStore, rec *replayRecord) {
					ids, unparsed := normalizeLocomoEvidence(q.Evidence)
					rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, unparsed...)
					for _, id := range ids {
						if !s.hasTurn("locomo", scope, id) {
							rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, id)
							continue
						}
						rec.EvidenceTurns = append(rec.EvidenceTurns, id)
						if captioned[id] {
							rec.Flags.CaptionEvidence = true
						}
					}
				},
			})
		}
	}
	return pb
}

func pooledBEAM(t *testing.T) *pooledBench {
	t.Helper()
	path := os.Getenv("BEAM_PATH")
	if path == "" {
		t.Fatal("set BEAM_PATH to a BEAM bucket file exported with evidence labels (scripts/export-beam.py)")
	}
	convs, digest := loadBEAMFile(t, path)
	pb := &pooledBench{name: "beam", digest: digest}
	t.Logf("BEAM: %s sha256 %s, %d conversations", filepath.Base(path), digest, len(convs))

	for _, conv := range convs {
		conv := conv
		facts, _, _ := beamFacts(conv, "beam")
		for i := range facts {
			m := facts[i].Metadata
			m["orig_session_id"] = m["session_id"]
			m["session_id"] = conv.ConversationID + "/" + m["session_id"]
			pb.origins = append(pb.origins, poolTurn{bench: "beam", scope: conv.ConversationID, key: m["chat_id"]})
		}
		pb.facts = append(pb.facts, facts...)
		now := beamLastAnchor(conv)
		for qi, q := range conv.Questions {
			q := q
			rec := replayRecord{
				Benchmark:      "beam",
				QuestionID:     fmt.Sprintf("%s-q%d", conv.ConversationID, qi),
				ConversationID: conv.ConversationID,
				Question:       q.Question,
				QuestionType:   q.Type,
				EvidenceTurns:  []string{},
			}
			if len(q.SourceChatIDs) > 0 && string(q.SourceChatIDs) != "null" {
				rec.EvidenceRoles = q.SourceChatIDs
			}
			if q.Type == "abstention" {
				rec.Flags.Abstention = true
				rec.Flags.Excluded = "abstention"
			}
			pb.questions = append(pb.questions, pooledQuestion{
				rec: rec, scope: conv.ConversationID, now: now,
				resolve: func(s *pooledStore, rec *replayRecord) {
					for _, id := range q.SourceChatIDsFlat {
						key := strconv.Itoa(id)
						if s.hasTurn("beam", conv.ConversationID, key) {
							rec.EvidenceTurns = append(rec.EvidenceTurns, key)
						} else {
							rec.Flags.UnresolvedEvidence = append(rec.Flags.UnresolvedEvidence, key)
						}
					}
				},
			})
		}
	}
	return pb
}
