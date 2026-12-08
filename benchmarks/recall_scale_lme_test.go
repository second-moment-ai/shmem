package benchmarks

// Labeled recall quality on a large store, with and without a time window.
//
// LongMemEval's own retrieval runs build one ~500-fact store per question,
// below the full-scan threshold, so every index ranks the whole store and a
// time filter only trims the result. The cost and the ranking behavior that
// matter on real archives — each index cutting to its top N, a time window
// applied before or after that cut — never come into play there.
//
// This puts every unique haystack session from the _s corpus (about 250k
// turns) into one store with its real date, then asks each question twice:
// unfiltered, and within a window from a week before its earliest gold
// session to a week after its latest. It reports how often the top 10 facts
// include a gold session (any, and all of them).
//
//	SHMEM_RECALL_LME_DIR=/path/store LONGMEMEVAL_PATH=.../longmemeval_s_cleaned.json \
//	  go test -run TestRecallScaleLMESeed -v -timeout 2h ./benchmarks/
//	SHMEM_RECALL_LME_DIR=/path/copy ... go test -run TestRecallScaleLMEMeasure ...
//
// Seed and measure as with TestRecallScaleSeed: oldest build seeds, each
// build measures its own copy. Embeddings follow SHMEM_EMBED_MODEL.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func recallLMEDir(t *testing.T) string {
	dir := os.Getenv("SHMEM_RECALL_LME_DIR")
	if dir == "" {
		t.Skip("set SHMEM_RECALL_LME_DIR to run the large-store LongMemEval benchmark")
	}
	return dir
}

func TestRecallScaleLMESeed(t *testing.T) {
	dir := recallLMEDir(t)
	items := loadLongMemEval(t)

	mdb, err := db.NewMemoryDB(dir, llm.NewMockLLM(), db.DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()
	if n, _ := mdb.Store.Len(); n > 0 {
		t.Fatalf("store at %s already has %d facts; seed into an empty directory", dir, n)
	}

	start := time.Now()
	seen := map[string]bool{}
	var batch []types.Fact
	flush := func() {
		if len(batch) == 0 {
			return
		}
		if _, err := mdb.InsertBatch(batch); err != nil {
			t.Fatal(err)
		}
		batch = batch[:0]
	}
	for _, item := range items {
		for i, sid := range item.HaystackSessionIDs {
			if seen[sid] || i >= len(item.HaystackSessions) || i >= len(item.HaystackDates) {
				continue
			}
			seen[sid] = true
			ts := parseLMEDate(item.HaystackDates[i])
			for turnIdx, turn := range item.HaystackSessions[i] {
				src := types.SourceUser
				if turn.Role == "assistant" {
					src = types.SourceLLM
				}
				batch = append(batch, types.Fact{
					ID:        types.NewFactID(),
					Content:   "[" + turn.Role + "] " + turn.Content,
					Source:    src,
					Timestamp: ts,
					Metadata:  map[string]string{"session_id": sid, "turn_idx": strconv.Itoa(turnIdx)},
				})
			}
			if len(batch) >= 5000 {
				flush()
			}
		}
	}
	flush()
	n, _ := mdb.Store.Len()
	t.Logf("seeded %d sessions, %d facts in %v", len(seen), n, time.Since(start).Round(time.Second))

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

func TestRecallScaleLMEMeasure(t *testing.T) {
	dir := recallLMEDir(t)
	label := os.Getenv("SHMEM_RECALL_SCALE_LABEL")
	items := loadLongMemEval(t)
	if v, err := strconv.Atoi(os.Getenv("SHMEM_RECALL_LME_LIMIT")); err == nil && v > 0 && v < len(items) {
		items = items[:v]
	}

	mdb, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()
	// A store seeded by an older binary predates the ranking index; asks
	// do not index, so index it all before measuring.
	if _, err := mdb.Store.IndexRanking(0); err != nil {
		t.Fatal(err)
	}
	n, _ := mdb.Store.Len()
	if _, err := mdb.Recall("warm", 1, 0); err != nil {
		t.Fatal(err)
	}

	type tally struct {
		any, all, asked int
		frac            float64
		lat             []float64
	}
	modes := map[string]*tally{"unfiltered": {}, "window": {}}
	for _, item := range items {
		gold := map[string]bool{}
		for _, sid := range item.AnswerSessionIDs {
			gold[sid] = true
		}
		var lo, hi time.Time
		for i, sid := range item.HaystackSessionIDs {
			if !gold[sid] || i >= len(item.HaystackDates) {
				continue
			}
			d := parseLMEDate(item.HaystackDates[i])
			if lo.IsZero() || d.Before(lo) {
				lo = d
			}
			if d.After(hi) {
				hi = d
			}
		}
		if len(gold) == 0 || lo.IsZero() {
			continue
		}
		window := db.RecallOptions{Since: lo.Add(-7 * 24 * time.Hour), Before: hi.Add(7 * 24 * time.Hour)}
		for name, opts := range map[string][]db.RecallOptions{"unfiltered": nil, "window": {window}} {
			start := time.Now()
			res, err := mdb.Recall(item.Question, 10, 0, opts...)
			if err != nil {
				t.Fatal(err)
			}
			m := modes[name]
			m.lat = append(m.lat, ms(time.Since(start)))
			hit := map[string]bool{}
			for _, f := range res.Facts {
				if sid := f.Metadata["session_id"]; gold[sid] {
					hit[sid] = true
				}
			}
			m.asked++
			if len(hit) > 0 {
				m.any++
			}
			if len(hit) == len(gold) {
				m.all++
			}
			m.frac += float64(len(hit)) / float64(len(gold))
		}
	}
	for name, m := range modes {
		if m.asked == 0 {
			continue
		}
		emit := func(metric string, v float64, unit string) {
			b, _ := json.Marshal(recallScaleMetric{Label: label, N: n, Metric: "lme_" + name + "_" + metric, Value: v, Unit: unit})
			fmt.Printf("RECALLSCALE %s\n", b)
		}
		emit("hit_any@10", 100*float64(m.any)/float64(m.asked), "%")
		emit("hit_all@10", 100*float64(m.all)/float64(m.asked), "%")
		emit("gold_frac@10", 100*m.frac/float64(m.asked), "%")
		emit("p50", median(m.lat), "ms")
		emit("questions", float64(m.asked), "count")
	}
}
