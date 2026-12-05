// Recall-at-scale benchmark: what recall costs on a large store, with and
// without a time filter, cold and warm, and after another process writes.
//
// It exists to measure the move of recall's query work into SQL (#118) one
// step at a time, so every number it prints is comparable across builds: the
// store is seeded once, deterministically, and each build measures a fresh
// copy of it.
//
// Two tests, both gated behind SHMEM_RECALL_SCALE_DIR (the store directory):
//
//	# seed N facts (default 600000), and embed them if an embedder is set
//	SHMEM_RECALL_SCALE_DIR=/path/store SHMEM_EMBED_PROVIDER=potion \
//	  SHMEM_EMBED_MODEL=potion-retrieval-32M \
//	  go test -run TestRecallScaleSeed -v -timeout 2h ./benchmarks/
//
//	# measure a copy of it (copy first: opening runs migrations)
//	SHMEM_RECALL_SCALE_DIR=/path/copy ... go test -run TestRecallScaleMeasure ...
//
// Seed with the oldest build under comparison, so newer builds' first open
// includes their migrations, as it would for a user upgrading.
//
// Measure prints one `RECALLSCALE {json}` line per metric. Latencies are
// medians over the query set; alloc is Go heap allocated per query (the
// SQLite driver is pure Go, so this includes SQLite's work); RSS is the
// process high-water mark (VmHWM on Linux, ru_maxrss elsewhere).
package benchmarks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// recallScaleEnd is the newest seeded timestamp; facts spread back 420 days.
var recallScaleEnd = time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC)

const recallScaleSpan = 420 * 24 * time.Hour

func recallScaleDir(t *testing.T) string {
	dir := os.Getenv("SHMEM_RECALL_SCALE_DIR")
	if dir == "" {
		t.Skip("set SHMEM_RECALL_SCALE_DIR to run the recall scale benchmark")
	}
	return dir
}

func recallScaleN() int {
	if n, err := strconv.Atoi(os.Getenv("SHMEM_RECALL_SCALE_N")); err == nil && n > 0 {
		return n
	}
	return 600_000
}

// recallScaleFacts generates facts i in [from, to) of a deterministic
// sequence: LongMemEval turns, ~3% of them long captured-output-like facts
// (several turns concatenated, 8–30KB), timestamps evenly spaced over the
// span with jitter.
func recallScaleFacts(corpus []string, n, from, to int) []types.Fact {
	out := make([]types.Fact, 0, to-from)
	step := recallScaleSpan / time.Duration(n)
	for i := from; i < to; i++ {
		rng := rand.New(rand.NewSource(int64(i) + 1))
		content := corpus[rng.Intn(len(corpus))]
		if rng.Intn(100) < 3 {
			var b strings.Builder
			target := 8_000 + rng.Intn(22_000)
			for b.Len() < target {
				b.WriteString(corpus[rng.Intn(len(corpus))])
				b.WriteByte('\n')
			}
			content = b.String()
		}
		src := scaleSources[weightedPick(rng, scaleSourceWeights)]
		ts := recallScaleEnd.Add(-recallScaleSpan + time.Duration(i)*step + time.Duration(rng.Int63n(int64(step))))
		out = append(out, types.Fact{
			ID:        types.NewFactID(),
			Content:   content,
			Source:    src,
			Timestamp: ts,
		})
	}
	return out
}

func TestRecallScaleSeed(t *testing.T) {
	dir := recallScaleDir(t)
	n := recallScaleN()
	corpus := loadCorpusContents()
	if len(corpus) < 1000 {
		t.Fatalf("corpus has %d entries; run scripts/fetch-datasets.sh oracle", len(corpus))
	}

	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), db.DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()

	have, err := mdb.Store.Len()
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	for i := have; i < n; i += 5000 {
		end := min(i+5000, n)
		if _, err := mdb.InsertBatch(recallScaleFacts(corpus, n, i, end)); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("seeded %d facts (%d new) in %v", n, n-have, time.Since(start).Round(time.Second))

	// With an embedder set, embed every fact and persist the vectors, so
	// measured runs start with a fully embedded store.
	if e := llm.EmbedderFromEnv(); e != nil {
		if err := llm.FetchEmbedder(context.Background(), e); err != nil {
			t.Fatal(err)
		}
		start = time.Now()
		if _, err := mdb.BackfillEmbeddings(nil); err != nil {
			t.Fatal(err)
		}
		t.Logf("embedded in %v", time.Since(start).Round(time.Second))
	}
}

// recallScaleQueries returns the first n LongMemEval oracle questions.
func recallScaleQueries(t *testing.T, n int) []string {
	data, err := os.ReadFile("../data/longmemeval/longmemeval_oracle.json")
	if err != nil {
		t.Fatalf("read oracle questions: %v (run scripts/fetch-datasets.sh oracle)", err)
	}
	var items []struct {
		Question string `json:"question"`
	}
	if err := json.Unmarshal(data, &items); err != nil {
		t.Fatal(err)
	}
	var qs []string
	for _, it := range items {
		if it.Question != "" {
			qs = append(qs, it.Question)
		}
		if len(qs) == n {
			break
		}
	}
	return qs
}

type recallScaleMetric struct {
	Label  string   `json:"label"`
	N      int      `json:"n"`
	Metric string   `json:"metric"`
	Value  float64  `json:"value"`
	Unit   string   `json:"unit"`
	Detail any      `json:"detail,omitempty"`
	IDs    []string `json:"ids,omitempty"`
	// Content holds a short hash of each returned fact's content. Compare
	// rankings across builds with these, not ids: the seeded store repeats
	// LongMemEval messages, and facts with identical content tie, so which
	// copy comes back can vary between runs of the same build.
	Content []string `json:"content,omitempty"`
}

func peakRSSMB() float64 {
	if b, err := os.ReadFile("/proc/self/status"); err == nil {
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "VmHWM:" {
				kb, _ := strconv.ParseFloat(f[1], 64)
				return kb / 1024
			}
		}
	}
	var ru syscall.Rusage
	if syscall.Getrusage(syscall.RUSAGE_SELF, &ru) == nil {
		if runtime.GOOS == "darwin" {
			return float64(ru.Maxrss) / (1 << 20)
		}
		return float64(ru.Maxrss) / 1024
	}
	return 0
}

func TestRecallScaleMeasure(t *testing.T) {
	dir := recallScaleDir(t)
	label := os.Getenv("SHMEM_RECALL_SCALE_LABEL")
	queries := recallScaleQueries(t, 8)

	emit := func(m recallScaleMetric) {
		m.Label = label
		b, _ := json.Marshal(m)
		fmt.Printf("RECALLSCALE %s\n", b)
	}

	start := time.Now()
	cache, err := db.NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatal(err)
	}
	defer cache.Close()
	mdb, release, err := cache.Get()
	if err != nil {
		t.Fatal(err)
	}
	n, _ := mdb.Store.Len()
	emit(recallScaleMetric{N: n, Metric: "open", Value: ms(time.Since(start)), Unit: "ms"})

	start = time.Now()
	if _, err := mdb.Recall(queries[0], 10, 0); err != nil {
		t.Fatal(err)
	}
	emit(recallScaleMetric{N: n, Metric: "cold_first_recall", Value: ms(time.Since(start)), Unit: "ms"})
	emit(recallScaleMetric{N: n, Metric: "rss_after_cold", Value: peakRSSMB(), Unit: "MB"})

	week := db.RecallOptions{Since: recallScaleEnd.Add(-7 * 24 * time.Hour)}
	mid := recallScaleEnd.Add(-recallScaleSpan / 2)
	month := db.RecallOptions{Since: mid, Before: mid.Add(30 * 24 * time.Hour)}
	modes := []struct {
		name string
		opts []db.RecallOptions
	}{
		{"unfiltered", nil},
		{"since_7d", []db.RecallOptions{week}},
		{"window_30d", []db.RecallOptions{month}},
	}
	for _, mode := range modes {
		var lat, alloc []float64
		var ids, hashes [][]string
		for _, q := range queries {
			runtime.GC()
			var m0, m1 runtime.MemStats
			runtime.ReadMemStats(&m0)
			start := time.Now()
			res, err := mdb.Recall(q, 10, 0, mode.opts...)
			lat = append(lat, ms(time.Since(start)))
			runtime.ReadMemStats(&m1)
			if err != nil {
				t.Fatal(err)
			}
			alloc = append(alloc, float64(m1.TotalAlloc-m0.TotalAlloc)/(1<<20))
			var got, sums []string
			for _, f := range res.Facts {
				got = append(got, string(f.ID))
				h := sha256.Sum256([]byte(f.Content))
				sums = append(sums, hex.EncodeToString(h[:6]))
			}
			ids = append(ids, got)
			hashes = append(hashes, sums)
		}
		emit(recallScaleMetric{N: n, Metric: mode.name + "_p50", Value: median(lat), Unit: "ms",
			Detail: map[string]float64{"max_ms": maxOf(lat), "alloc_mb_p50": median(alloc)}})
		for i, got := range ids {
			emit(recallScaleMetric{N: n, Metric: mode.name + "_ids", Value: float64(i), Unit: "query", IDs: got, Content: hashes[i]})
		}
	}

	// Another process writes; the cached handle notices on its next Get and
	// the next recall pays whatever a reload costs. The same query is timed
	// warm first, so the reload's own cost is the difference.
	start = time.Now()
	if _, err := mdb.Recall(queries[1], 10, 0); err != nil {
		t.Fatal(err)
	}
	warm := time.Since(start)
	other, err := store.Open(dir + "/facts")
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Add(types.Fact{ID: types.NewFactID(), Content: "external write", Source: types.SourceTool, Timestamp: recallScaleEnd}); err != nil {
		t.Fatal(err)
	}
	other.Close()
	release()
	start = time.Now()
	mdb, release, err = cache.Get()
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := mdb.Recall(queries[1], 10, 0); err != nil {
		t.Fatal(err)
	}
	after := time.Since(start)
	emit(recallScaleMetric{N: n, Metric: "recall_after_external_write", Value: ms(after), Unit: "ms"})
	emit(recallScaleMetric{N: n, Metric: "reload_overhead", Value: ms(after - warm), Unit: "ms"})
	emit(recallScaleMetric{N: n, Metric: "rss_peak", Value: peakRSSMB(), Unit: "MB"})
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	if len(s) == 0 {
		return 0
	}
	return s[len(s)/2]
}

func maxOf(v []float64) float64 {
	m := 0.0
	for _, x := range v {
		m = max(m, x)
	}
	return m
}
