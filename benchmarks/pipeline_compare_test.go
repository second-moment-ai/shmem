package benchmarks

import (
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TestLMEPipelineRetrievalCompare asks every LongMemEval question two ways
// against the same store — the harness's direct db.Recall, and the product's
// qa.Pipeline.Ask with its ranking stages — and reports, by question type,
// how much of the gold evidence reaches the context each way and how many
// facts each sends. No model calls: deterministic and free, about a minute
// and a half on longmemeval_s_cleaned.
//
// The pipeline arm asks at the harness's budget, so only the ranking
// differs; with SHMEM_BENCH_RETRIEVAL=pipeline-own-budget it routes its own
// budget instead, as the product does. SHMEM_QA_* settings shape that arm
// as they would `shmem ask` (SHMEM_QA_SESSION_LINKS=0, for one).
//
//	SHMEM_BENCH_PIPELINE_COMPARE=1 SHMEM_BENCH_TYPE_BUDGETS=1 \
//	  LONGMEMEVAL_PATH=.../longmemeval_s_cleaned.json \
//	  go test -tags sqlite_fts5 -run TestLMEPipelineRetrievalCompare -v -timeout 0 ./benchmarks/
func TestLMEPipelineRetrievalCompare(t *testing.T) {
	if os.Getenv("SHMEM_BENCH_PIPELINE_COMPARE") != "1" {
		t.Skip("set SHMEM_BENCH_PIPELINE_COMPARE=1")
	}
	items := loadLongMemEval(t)
	requireWorkingEmbedder(t)
	ownBudget := retrievalMode() == retrievalPipelineOwnBudget
	t.Logf("pipeline arm: %s budget", map[bool]string{false: "the harness's", true: "its own"}[ownBudget])

	type arm struct{ sessAll, sessFrac, turnFrac, facts float64 }
	type row struct {
		typ       string
		old, pipe arm
		hasTurns  bool
	}
	score := func(item longMemEvalItem, facts []types.Fact) (arm, bool) {
		sess := map[string]bool{}
		turns := map[string]bool{}
		for _, f := range facts {
			sess[f.Metadata["session_id"]] = true
			turns[f.Metadata["session_id"]+"/"+f.Metadata["turn_idx"]] = true
		}
		var a arm
		a.facts = float64(len(facts))
		hit := 0
		for _, s := range item.AnswerSessionIDs {
			if sess[s] {
				hit++
			}
		}
		if n := len(item.AnswerSessionIDs); n > 0 {
			a.sessFrac = float64(hit) / float64(n)
			if hit == n {
				a.sessAll = 1
			}
		}
		gold, got := 0, 0
		for si, sid := range item.HaystackSessionIDs {
			if si >= len(item.HaystackSessions) {
				break
			}
			for ti, turn := range item.HaystackSessions[si] {
				if turn.HasAnswer {
					gold++
					if turns[fmt.Sprintf("%s/%d", sid, ti)] {
						got++
					}
				}
			}
		}
		if gold > 0 {
			a.turnFrac = float64(got) / float64(gold)
		}
		return a, gold > 0
	}

	rows := make([]row, len(items))
	sem := make(chan struct{}, 8)
	var wg sync.WaitGroup
	for i, item := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int, item longMemEvalItem) {
			defer wg.Done()
			defer func() { <-sem }()
			memDB, _, _ := buildDBForItem(t, item, t.TempDir())
			defer memDB.Close()
			budget := budgetForItem(item, 50)
			if n, _ := memDB.Len(); n <= 200 && n > budget {
				budget = n
			}
			oldRes, err := memDB.Recall(item.Question, budget, 0)
			if err != nil {
				t.Errorf("%s recall: %v", item.QuestionID, err)
				return
			}
			pipeRes, err := pipelineRecall(memDB, item, budget, ownBudget)
			if err != nil {
				t.Errorf("%s pipeline: %v", item.QuestionID, err)
				return
			}
			o, has := score(item, oldRes.Facts)
			p, _ := score(item, pipeRes.Facts)
			rows[i] = row{typ: item.QuestionType, old: o, pipe: p, hasTurns: has}
		}(i, item)
	}
	wg.Wait()

	byType := map[string][]row{"ALL": nil}
	for _, r := range rows {
		byType[r.typ] = append(byType[r.typ], r)
		byType["ALL"] = append(byType["ALL"], r)
	}
	keys := make([]string, 0, len(byType))
	for k := range byType {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("%-26s %4s | %-21s | %-21s | %-21s | %-11s", "type", "n", "all gold sess old→new", "gold sess frac", "gold turns", "facts")
	for _, k := range keys {
		rs := byType[k]
		var o, p arm
		nt := 0
		better, worse := 0, 0
		for _, r := range rs {
			o.sessAll += r.old.sessAll
			p.sessAll += r.pipe.sessAll
			o.sessFrac += r.old.sessFrac
			p.sessFrac += r.pipe.sessFrac
			o.facts += r.old.facts
			p.facts += r.pipe.facts
			if r.hasTurns {
				nt++
				o.turnFrac += r.old.turnFrac
				p.turnFrac += r.pipe.turnFrac
			}
			if r.pipe.turnFrac+r.pipe.sessFrac > r.old.turnFrac+r.old.sessFrac {
				better++
			} else if r.pipe.turnFrac+r.pipe.sessFrac < r.old.turnFrac+r.old.sessFrac {
				worse++
			}
		}
		n := float64(len(rs))
		t.Logf("%-26s %4d | %6.1f%% → %6.1f%%     | %6.1f%% → %6.1f%%     | %6.1f%% → %6.1f%%     | %4.0f → %4.0f   (+%d/-%d q)",
			k, len(rs), 100*o.sessAll/n, 100*p.sessAll/n, 100*o.sessFrac/n, 100*p.sessFrac/n,
			100*o.turnFrac/float64(max(nt, 1)), 100*p.turnFrac/float64(max(nt, 1)), o.facts/n, p.facts/n, better, worse)
	}
}
