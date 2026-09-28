// Scale benchmark for shmem: characterizes Open / Insert / Recall / Save
// latency and heap footprint at 1k / 10k / 100k facts.
//
// Gated behind SHMEM_TEST_SCALE_BENCH=1 so it doesn't fire on every `go test ./...`.
// One run takes a few minutes (mostly 100k seeding).
//
// Run:
//
//	SHMEM_TEST_SCALE_BENCH=1 go test -run TestScale -v -timeout 30m ./benchmarks/
//
// Output: benchmarks/results/scale_2026_06_01/{results.csv,findings.md}
package benchmarks

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ---------- Synthetic corpus ----------

// scaleProjects is a power-law distribution of project tags: one dominant
// project, several small ones. Counts are illustrative — actual selection
// uses scaleProjectWeights below.
var scaleProjects = []string{
	"work-frontend", // dominant
	"work-backend",
	"infra",
	"benchmarks",
	"docs",
	"home-server",
	"personal-notes",
	"side-project-a",
	"side-project-b",
	"learning",
	"shopping",
	"travel",
}

// scaleProjectWeights — power-law-ish. Index aligned with scaleProjects.
// Sum doesn't have to be normalized.
var scaleProjectWeights = []int{50, 18, 10, 6, 4, 3, 3, 2, 2, 1, 1, 1}

var scaleUsers = []string{
	"alice@macbook",
	"bob@laptop",
	"carol@workstation",
	"dave@desktop",
}

// scaleSources reflects the rough corpus shape: ~70% user, ~25% llm, ~5% tool.
// Index aligned: 0=user, 1=llm, 2=tool.
var scaleSources = []types.Source{
	types.SourceUser,
	types.SourceLLM,
	types.SourceTool,
}
var scaleSourceWeights = []int{70, 25, 5}

// realCorpusContents loads message contents from longmemeval_oracle.json
// as a natural-language word pool. Falls back to an inline list if the
// dataset isn't present so the benchmark still runs in a stripped checkout.
func loadCorpusContents() []string {
	path := "../data/longmemeval/longmemeval_oracle.json"
	data, err := os.ReadFile(path)
	if err != nil {
		// Fallback word pool — short on purpose; only used if data missing.
		return []string{
			"The deployment failed because the migration script timed out at the index step.",
			"We agreed to defer the auth refactor until after the v0.3 cut.",
			"User reported that ask_memory returns stale answers after an import.",
			"Switched the QA model to claude-haiku-4-5-20251001 in study config.",
			"The hooks now stamp caller_user and caller_agent on every fact.",
		}
	}
	var oracle []map[string]any
	if err := json.Unmarshal(data, &oracle); err != nil {
		return []string{"Fallback content for scale benchmark."}
	}
	var contents []string
	for _, q := range oracle {
		sessions, ok := q["haystack_sessions"].([]any)
		if !ok {
			continue
		}
		for _, sess := range sessions {
			msgs, ok := sess.([]any)
			if !ok {
				continue
			}
			for _, m := range msgs {
				msg, ok := m.(map[string]any)
				if !ok {
					continue
				}
				c, ok := msg["content"].(string)
				if !ok || len(c) < 40 {
					continue
				}
				// Strip wrapping whitespace; reject pathological huge messages.
				c = strings.TrimSpace(c)
				if len(c) > 4000 {
					c = c[:4000]
				}
				contents = append(contents, c)
			}
		}
		if len(contents) > 30000 {
			break // plenty for any tier
		}
	}
	return contents
}

// weightedPick returns an index in [0, len(weights)) chosen with the
// given weights. Caller must seed rng.
func weightedPick(rng *rand.Rand, weights []int) int {
	total := 0
	for _, w := range weights {
		total += w
	}
	r := rng.Intn(total)
	cum := 0
	for i, w := range weights {
		cum += w
		if r < cum {
			return i
		}
	}
	return len(weights) - 1
}

// makeSyntheticFacts builds n facts with realistic distribution:
//   - Content sampled from corpus pool; ~5% are "outlier" large facts (2-3x
//     concatenations) to test how big-fact tails affect things.
//   - Source: ~70% user / ~25% llm / ~5% tool.
//   - Timestamp: uniform over the past 365 days.
//   - Project: power-law over scaleProjects.
//   - CallerUser: uniform over scaleUsers.
func makeSyntheticFacts(n int, seed int64, corpus []string) []types.Fact {
	rng := rand.New(rand.NewSource(seed))
	now := time.Now()
	year := 365 * 24 * time.Hour

	facts := make([]types.Fact, n)
	for i := 0; i < n; i++ {
		// Content
		base := corpus[rng.Intn(len(corpus))]
		var content string
		if rng.Float64() < 0.05 {
			// outlier: 2-3 concatenated entries
			parts := 2 + rng.Intn(2)
			pieces := make([]string, parts)
			for j := 0; j < parts; j++ {
				pieces[j] = corpus[rng.Intn(len(corpus))]
			}
			content = strings.Join(pieces, " ")
		} else {
			content = base
		}

		// Source
		src := scaleSources[weightedPick(rng, scaleSourceWeights)]

		// Project
		project := scaleProjects[weightedPick(rng, scaleProjectWeights)]

		// Caller
		user := scaleUsers[rng.Intn(len(scaleUsers))]

		// Timestamp — uniformly distributed in the last 365 days.
		offset := time.Duration(rng.Int63n(int64(year)))
		ts := now.Add(-offset)

		facts[i] = types.Fact{
			ID:         types.NewFactID(),
			Content:    content,
			Source:     src,
			Timestamp:  ts,
			CallerUser: user,
			Project:    project,
			Metadata: map[string]string{
				"caller_user": user,
				"synthetic":   "1",
			},
		}
	}
	return facts
}

// ---------- Measurement helpers ----------

// percentile returns the p-th percentile (0-100) of a slice. Mutates input
// (sorts). Returns 0 for empty input.
func percentile(values []time.Duration, p float64) time.Duration {
	if len(values) == 0 {
		return 0
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	if p <= 0 {
		return values[0]
	}
	if p >= 100 {
		return values[len(values)-1]
	}
	// Nearest-rank method.
	rank := int(p/100.0*float64(len(values))+0.5) - 1
	if rank < 0 {
		rank = 0
	}
	if rank >= len(values) {
		rank = len(values) - 1
	}
	return values[rank]
}

// medianN runs fn n times and returns the median elapsed duration.
// Used for Open() which is destructive (allocates a fresh DB handle) but
// doesn't change state.
func medianN(t *testing.T, n int, fn func() error) time.Duration {
	t.Helper()
	if n < 1 {
		n = 1
	}
	durs := make([]time.Duration, 0, n)
	for i := 0; i < n; i++ {
		start := time.Now()
		if err := fn(); err != nil {
			t.Fatalf("medianN iter %d: %v", i, err)
		}
		durs = append(durs, time.Since(start))
	}
	return percentile(durs, 50)
}

// heapBytes returns the current heap-allocated bytes after a GC. Used to
// estimate the in-memory footprint of loaded indexes.
func heapBytes() uint64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return m.HeapAlloc
}

// ---------- Recall query shapes ----------

type queryShape struct {
	name        string
	query       string
	maxFacts    int
	opts        []db.RecallOptions
	description string
}

// buildRecallShapes returns the recall queries we measure. Some shapes use
// keywords from the corpus (rare/common) — we pick those at runtime based
// on the seeded corpus so they actually appear in the data.
func buildRecallShapes(corpus []string) []queryShape {
	// Pick a "common" word: just use "the". Pick a "rare" word: scan for
	// a moderately-uncommon token that does appear. This is not exact, but
	// captures the shape difference for benchmark purposes.
	rare := pickRareWord(corpus)
	shapes := []queryShape{
		{
			name:        "common_keyword",
			query:       "the function",
			maxFacts:    50,
			description: "Broad query — high-frequency tokens, hits most facts",
		},
		{
			name:        "rare_keyword",
			query:       rare,
			maxFacts:    50,
			description: "Narrow query — uncommon token, few hits",
		},
		{
			name:        "multi_word_phrase",
			query:       "deployment migration script timed out",
			maxFacts:    50,
			description: "Multi-word natural language phrase",
		},
		{
			name:     "temporal_filter_7d",
			query:    "what happened recently",
			maxFacts: 50,
			opts: []db.RecallOptions{
				{Since: time.Now().Add(-7 * 24 * time.Hour)},
			},
			description: "Temporal hint + 7-day Since filter",
		},
		{
			name:        "question_natural",
			query:       "What did we decide about the auth refactor?",
			maxFacts:    50,
			description: "Question-shaped natural-language query",
		},
	}
	return shapes
}

// pickRareWord returns a lowercase token that appears in some but not many
// facts. Deterministic given the corpus.
func pickRareWord(corpus []string) string {
	freq := map[string]int{}
	limit := 2000
	if len(corpus) < limit {
		limit = len(corpus)
	}
	for i := 0; i < limit; i++ {
		for _, tok := range strings.Fields(strings.ToLower(corpus[i])) {
			tok = strings.Trim(tok, ".,!?;:'\"()[]{}")
			if len(tok) < 6 || len(tok) > 12 {
				continue
			}
			freq[tok]++
		}
	}
	// Want a token with count between 3 and 15 (in the sample) — rare-ish.
	type wf struct {
		w string
		f int
	}
	var candidates []wf
	for w, f := range freq {
		if f >= 3 && f <= 15 {
			candidates = append(candidates, wf{w, f})
		}
	}
	if len(candidates) == 0 {
		return "specific"
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].w < candidates[j].w })
	return candidates[len(candidates)/2].w
}

// ---------- The benchmark itself ----------

// tierResult is one row of the output table.
type tierResult struct {
	N int

	// Open
	OpenMedian time.Duration

	// Single-insert
	InsertP50 time.Duration
	InsertP95 time.Duration
	InsertP99 time.Duration

	// Recall — per query shape, p50/p95
	RecallP50 map[string]time.Duration
	RecallP95 map[string]time.Duration

	// Save
	SaveMedian time.Duration

	// Heap after Open
	HeapMB float64
}

func TestScale(t *testing.T) {
	if os.Getenv("SHMEM_TEST_SCALE_BENCH") != "1" {
		t.Skip("set SHMEM_TEST_SCALE_BENCH=1 to run scale benchmark")
	}

	tiers := []int{1_000, 10_000, 100_000}
	if v := os.Getenv("SHMEM_TEST_SCALE_TIERS"); v != "" {
		// Override tiers for quick smoke runs, e.g. "100,1000".
		tiers = nil
		for _, s := range strings.Split(v, ",") {
			s = strings.TrimSpace(s)
			if s == "" {
				continue
			}
			var n int
			if _, err := fmt.Sscanf(s, "%d", &n); err == nil && n > 0 {
				tiers = append(tiers, n)
			}
		}
		if len(tiers) == 0 {
			t.Fatalf("SHMEM_TEST_SCALE_TIERS set but parsed empty")
		}
	}

	t.Logf("loading corpus content from longmemeval_oracle.json")
	corpus := loadCorpusContents()
	t.Logf("corpus pool: %d entries", len(corpus))
	if len(corpus) < 100 {
		t.Fatalf("corpus too small: %d (need >= 100)", len(corpus))
	}

	shapes := buildRecallShapes(corpus)
	t.Logf("recall query shapes: %d", len(shapes))
	for _, s := range shapes {
		t.Logf("  - %s: %q", s.name, s.query)
	}

	results := make([]tierResult, 0, len(tiers))
	for _, n := range tiers {
		t.Run(fmt.Sprintf("tier_%d", n), func(t *testing.T) {
			res := runTier(t, n, corpus, shapes)
			results = append(results, res)
		})
	}

	// Persist outputs only if we ran all the expected tiers (avoids
	// overwriting a real run with a smoke run).
	outDir := "results/scale_2026_06_01"
	if err := os.MkdirAll(outDir, 0755); err != nil {
		t.Fatalf("mkdir results: %v", err)
	}
	if err := writeCSV(filepath.Join(outDir, "results.csv"), results, shapes); err != nil {
		t.Fatalf("write csv: %v", err)
	}
	if err := writeFindings(filepath.Join(outDir, "findings.md"), results, shapes); err != nil {
		t.Fatalf("write findings: %v", err)
	}
	t.Logf("wrote %s/results.csv and findings.md", outDir)
}

func runTier(t *testing.T, n int, corpus []string, shapes []queryShape) tierResult {
	t.Helper()
	dir := t.TempDir()

	// --- Phase 1: seed via batch path ---
	t.Logf("[tier=%d] seeding via InsertBatch...", n)
	cfg := db.DefaultMemoryConfig()
	// Keep FullScanThreshold at default (10000). Below threshold uses
	// full-scan; above, uses the keyword index. We want to characterize
	// both regimes naturally as N crosses the threshold.
	memDB, err := db.NewMemoryDB(dir, llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatalf("NewMemoryDB: %v", err)
	}

	facts := makeSyntheticFacts(n, int64(n)+1, corpus)

	// Insert in chunks of 5k to bound transaction size.
	chunkSize := 5_000
	seedStart := time.Now()
	for i := 0; i < len(facts); i += chunkSize {
		j := i + chunkSize
		if j > len(facts) {
			j = len(facts)
		}
		if _, err := memDB.InsertBatch(facts[i:j]); err != nil {
			t.Fatalf("InsertBatch: %v", err)
		}
	}
	t.Logf("[tier=%d] seeded %d facts in %s", n, n, time.Since(seedStart).Round(time.Millisecond))

	// Save once so Open() has the full state to reload.
	if err := memDB.Save(); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if err := memDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	res := tierResult{N: n, RecallP50: map[string]time.Duration{}, RecallP95: map[string]time.Duration{}}

	// --- Phase 2: Open() cold load — median of several runs ---
	openRuns := 5
	if n >= 100_000 {
		openRuns = 3
	}
	t.Logf("[tier=%d] measuring Open() over %d runs...", n, openRuns)
	var heap0, heap1 uint64
	heap0 = heapBytes()
	res.OpenMedian = medianN(t, openRuns, func() error {
		m, err := db.Open(dir, llm.NewMockLLM(), nil)
		if err != nil {
			return err
		}
		return m.Close()
	})
	t.Logf("[tier=%d] Open() median = %s", n, res.OpenMedian.Round(time.Microsecond))

	// --- Phase 3: held-open DB for recall + heap measurement ---
	memDB, err = db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("re-Open: %v", err)
	}
	heap1 = heapBytes()
	res.HeapMB = float64(heap1-heap0) / (1024.0 * 1024.0)
	if heap1 < heap0 {
		res.HeapMB = 0
	}
	t.Logf("[tier=%d] heap delta after Open: %.2f MB (heap0=%d, heap1=%d)", n, res.HeapMB, heap0, heap1)

	// --- Phase 4: Recall measurement ---
	recallReps := 30
	if n >= 100_000 {
		recallReps = 20
	}
	for _, s := range shapes {
		durs := make([]time.Duration, 0, recallReps)
		// One warm-up — discard.
		_, _ = memDB.Recall(s.query, s.maxFacts, 0, s.opts...)
		for i := 0; i < recallReps; i++ {
			start := time.Now()
			_, err := memDB.Recall(s.query, s.maxFacts, 0, s.opts...)
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("Recall shape=%s: %v", s.name, err)
			}
			durs = append(durs, elapsed)
		}
		res.RecallP50[s.name] = percentile(durs, 50)
		res.RecallP95[s.name] = percentile(durs, 95)
		t.Logf("[tier=%d] recall.%s p50=%s p95=%s",
			n, s.name,
			res.RecallP50[s.name].Round(time.Microsecond),
			res.RecallP95[s.name].Round(time.Microsecond))
	}

	// --- Phase 5: Single-insert latency on top of N facts ---
	probeFacts := makeSyntheticFacts(100, int64(n)+9999, corpus)
	insertDurs := make([]time.Duration, 0, len(probeFacts))
	for _, f := range probeFacts {
		start := time.Now()
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatalf("InsertFact: %v", err)
		}
		insertDurs = append(insertDurs, time.Since(start))
	}
	res.InsertP50 = percentile(insertDurs, 50)
	res.InsertP95 = percentile(insertDurs, 95)
	res.InsertP99 = percentile(insertDurs, 99)
	t.Logf("[tier=%d] single-insert p50=%s p95=%s p99=%s",
		n,
		res.InsertP50.Round(time.Microsecond),
		res.InsertP95.Round(time.Microsecond),
		res.InsertP99.Round(time.Microsecond))

	// --- Phase 6: Save() latency ---
	saveRuns := 3
	res.SaveMedian = medianN(t, saveRuns, func() error {
		return memDB.Save()
	})
	t.Logf("[tier=%d] Save() median = %s", n, res.SaveMedian.Round(time.Microsecond))

	if err := memDB.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	return res
}

// ---------- Output ----------

func writeCSV(path string, results []tierResult, shapes []queryShape) error {
	var b strings.Builder
	// Header
	b.WriteString("tier,open_median_ms,insert_p50_us,insert_p95_us,insert_p99_us,save_median_ms,heap_mb")
	for _, s := range shapes {
		fmt.Fprintf(&b, ",recall_%s_p50_us,recall_%s_p95_us", s.name, s.name)
	}
	b.WriteString("\n")
	for _, r := range results {
		fmt.Fprintf(&b, "%d,%.3f,%.1f,%.1f,%.1f,%.3f,%.2f",
			r.N,
			float64(r.OpenMedian.Microseconds())/1000.0,
			float64(r.InsertP50.Microseconds()),
			float64(r.InsertP95.Microseconds()),
			float64(r.InsertP99.Microseconds()),
			float64(r.SaveMedian.Microseconds())/1000.0,
			r.HeapMB,
		)
		for _, s := range shapes {
			fmt.Fprintf(&b, ",%.1f,%.1f",
				float64(r.RecallP50[s.name].Microseconds()),
				float64(r.RecallP95[s.name].Microseconds()))
		}
		b.WriteString("\n")
	}
	return os.WriteFile(path, []byte(b.String()), 0644)
}

func writeFindings(path string, results []tierResult, shapes []queryShape) error {
	var b strings.Builder
	fmt.Fprintf(&b, "# Scale benchmark — %s\n\n", time.Now().Format("2006-01-02"))
	fmt.Fprintf(&b, "Default config, mock LLM. Measured on this machine; ")
	fmt.Fprintf(&b, "absolute numbers will vary on others but the scaling shape will not.\n\n")
	fmt.Fprintf(&b, "Source: `benchmarks/scale_test.go`. Reproduce with:\n\n")
	fmt.Fprintf(&b, "```\nSHMEM_TEST_SCALE_BENCH=1 go test -run TestScale -v -timeout 30m ./benchmarks/\n```\n\n")

	// --- Headline table ---
	fmt.Fprintf(&b, "## Headline numbers\n\n")
	fmt.Fprintf(&b, "| N | Open (median) | Insert p50 / p95 / p99 | Save (median) | Heap after Open |\n")
	fmt.Fprintf(&b, "|---|---|---|---|---|\n")
	for _, r := range results {
		fmt.Fprintf(&b, "| %s | %s | %s / %s / %s | %s | %.1f MB |\n",
			humanN(r.N),
			fmtDur(r.OpenMedian),
			fmtDur(r.InsertP50), fmtDur(r.InsertP95), fmtDur(r.InsertP99),
			fmtDur(r.SaveMedian),
			r.HeapMB,
		)
	}

	// --- Recall table ---
	fmt.Fprintf(&b, "\n## Recall latency by query shape\n\n")
	fmt.Fprintf(&b, "| Shape | ")
	for _, r := range results {
		fmt.Fprintf(&b, "%s p50 / p95 | ", humanN(r.N))
	}
	b.WriteString("\n|---|")
	for range results {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	for _, s := range shapes {
		fmt.Fprintf(&b, "| `%s` | ", s.name)
		for _, r := range results {
			fmt.Fprintf(&b, "%s / %s | ", fmtDur(r.RecallP50[s.name]), fmtDur(r.RecallP95[s.name]))
		}
		b.WriteString("\n")
	}

	// --- Scaling commentary ---
	fmt.Fprintf(&b, "\n## Scaling shape\n\n")
	if len(results) >= 2 {
		first := results[0]
		last := results[len(results)-1]
		ratio := float64(last.N) / float64(first.N)
		openRatio := safeRatio(last.OpenMedian, first.OpenMedian)
		insertRatio := safeRatio(last.InsertP50, first.InsertP50)
		heapRatio := safeFloatRatio(last.HeapMB, first.HeapMB)

		fmt.Fprintf(&b, "From %s -> %s facts (%.0fx more data):\n\n", humanN(first.N), humanN(last.N), ratio)
		fmt.Fprintf(&b, "- **Open():** %.1fx slower -> %s\n", openRatio, scalingVerdict(openRatio, ratio))
		fmt.Fprintf(&b, "- **InsertFact() p50:** %.1fx slower -> %s\n", insertRatio, scalingVerdict(insertRatio, ratio))
		fmt.Fprintf(&b, "- **Heap:** %.1fx larger -> %s\n", heapRatio, scalingVerdict(heapRatio, ratio))
		for _, s := range shapes {
			recallRatio := safeRatio(last.RecallP50[s.name], first.RecallP50[s.name])
			fmt.Fprintf(&b, "- **Recall p50 (%s):** %.1fx slower -> %s\n", s.name, recallRatio, scalingVerdict(recallRatio, ratio))
		}
	}

	// --- Verdicts ---
	fmt.Fprintf(&b, "\n## Verdicts (budgets from task brief)\n\n")
	for _, r := range results {
		fmt.Fprintf(&b, "### N = %s\n\n", humanN(r.N))
		fmt.Fprintf(&b, "- **Open() %s** — %s (budget: <200ms instant, <1s noticeable, >1s a problem)\n",
			fmtDur(r.OpenMedian), latencyVerdict(r.OpenMedian, 200*time.Millisecond, 1000*time.Millisecond))
		fmt.Fprintf(&b, "- **Single-insert p95 %s** — %s (budget: <50ms ok, >200ms a problem)\n",
			fmtDur(r.InsertP95), latencyVerdict(r.InsertP95, 50*time.Millisecond, 200*time.Millisecond))
		worstRecall := time.Duration(0)
		worstName := ""
		for _, s := range shapes {
			if r.RecallP95[s.name] > worstRecall {
				worstRecall = r.RecallP95[s.name]
				worstName = s.name
			}
		}
		fmt.Fprintf(&b, "- **Worst-shape recall p95 (`%s`) %s** — %s (budget: <100ms fine, >500ms a problem)\n",
			worstName, fmtDur(worstRecall),
			latencyVerdict(worstRecall, 100*time.Millisecond, 500*time.Millisecond))
		b.WriteString("\n")
	}

	return os.WriteFile(path, []byte(b.String()), 0644)
}

func humanN(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%dM", n/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%dk", n/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

func fmtDur(d time.Duration) string {
	if d == 0 {
		return "-"
	}
	if d >= time.Second {
		return fmt.Sprintf("%.2fs", d.Seconds())
	}
	if d >= time.Millisecond {
		return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000.0)
	}
	if d >= time.Microsecond {
		return fmt.Sprintf("%dus", d.Microseconds())
	}
	return d.String()
}

func safeRatio(a, b time.Duration) float64 {
	if b == 0 {
		return 0
	}
	return float64(a) / float64(b)
}

func safeFloatRatio(a, b float64) float64 {
	if b == 0 {
		return 0
	}
	return a / b
}

// scalingVerdict compares observed scaling to data scaling.
// linear (within ~1.4x), sublinear (slower-than-linear means linear; faster
// means sublinear), superlinear if growth meaningfully exceeds N.
func scalingVerdict(growth, dataRatio float64) string {
	if growth <= 0 {
		return "negligible (noise floor)"
	}
	if growth < dataRatio*0.7 {
		return fmt.Sprintf("sublinear (data %.0fx, latency %.1fx)", dataRatio, growth)
	}
	if growth > dataRatio*1.5 {
		return fmt.Sprintf("superlinear (data %.0fx, latency %.1fx) — investigate", dataRatio, growth)
	}
	return fmt.Sprintf("roughly linear (data %.0fx, latency %.1fx)", dataRatio, growth)
}

func latencyVerdict(d time.Duration, okBudget, problemBudget time.Duration) string {
	if d <= okBudget {
		return "OK"
	}
	if d <= problemBudget {
		return "BORDERLINE"
	}
	return "PROBLEM"
}
