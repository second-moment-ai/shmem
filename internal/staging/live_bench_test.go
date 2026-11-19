package staging

import (
	"encoding/json"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

const benchRules = `settings:
  default-target: team-memories
rules:
  - title: milestones
    criteria: something was merged, deployed, released, or a milestone completed
    mode: share
  - title: decisions
    criteria: decisions with lasting consequences — architecture, dependencies, data formats
    mode: share
  - title: dead-ends
    criteria: approaches that were tried and abandoned, and why
    mode: share
  - title: gotchas
    criteria: bugs or gotchas that cost real time to figure out
    mode: share
never:
  - title: credentials
    criteria: secrets, tokens, API keys, passwords, or connection strings
  - title: personal
    criteria: personal details about individuals, or personnel/HR matters
`

type benchFact struct {
	ID, TS, Source, Content string
}

// TestLiveBench times the live classifier over recorded turns
// (EXPERIMENTAL; skipped unless BENCH_TURNS names a turns file): each
// window's turns run in order, as the live path would see them, on each
// model in BENCH_MODELS, writing one JSON line per call to BENCH_OUT.
func TestLiveBench(t *testing.T) {
	path := os.Getenv("BENCH_TURNS")
	if path == "" {
		t.Skip()
	}
	var turns []struct {
		Window int
		Ctx    []benchFact
		Fresh  []benchFact
	}
	data, _ := os.ReadFile(path)
	if err := json.Unmarshal(data, &turns); err != nil {
		t.Fatal(err)
	}
	cfg, _ := ParseRules([]byte(benchRules))
	rules := cfg.liveRules()
	conv := func(fs []benchFact) []types.Fact {
		var out []types.Fact
		for _, f := range fs {
			ts, _ := time.Parse(time.RFC3339Nano, f.TS)
			out = append(out, types.Fact{ID: types.FactID(f.ID), Content: f.Content, Source: types.ParseSource(f.Source), Timestamp: ts})
		}
		return out
	}
	out, _ := os.Create(os.Getenv("BENCH_OUT"))
	defer out.Close()
	var omu sync.Mutex
	partial := os.Getenv("SHMEM_LIVE_PARTIAL") == "on"
	byWindow := map[int][]int{}
	for i, tn := range turns {
		byWindow[tn.Window] = append(byWindow[tn.Window], i)
	}
	for _, model := range strings.Split(os.Getenv("BENCH_MODELS"), ",") {
		a, _ := llm.NewAnthropicLLM(model, 2048)
		a.Thinking = os.Getenv("BENCH_THINKING")
		var wg sync.WaitGroup
		for _, idxs := range byWindow {
			wg.Add(1)
			go func(idxs []int) {
				defer wg.Done()
				var logIDs [][]string
				byID := map[string]types.Fact{}
				var live []Item
				for _, i := range idxs {
					fresh := conv(turns[i].Fresh)
					var logTurns [][]types.Fact
					for _, ids := range logIDs {
						var t []types.Fact
						for _, id := range ids {
							t = append(t, byID[id])
						}
						logTurns = append(logTurns, t)
					}
					t0 := time.Now()
					noms, u, err := classifyLive(a, rules, cfg.Never, live, logTurns, fresh, partial)
					rec := map[string]any{"model": model, "turn": i, "dur": time.Since(t0).Seconds(), "usage": u, "noms": noms,
						"fresh": len(fresh), "ctx": len(logTurns), "cache": os.Getenv("SHMEM_LIVE_CACHE") != "off", "partial": partial,
						"log": os.Getenv("SHMEM_LIVE_LOG")}
					if err != nil {
						rec["err"] = err.Error()
					}
					b, _ := json.Marshal(rec)
					omu.Lock()
					out.Write(append(b, '\n'))
					omu.Unlock()
					for _, n := range noms {
						if n.Continues == "" {
							live = append(live, Item{Title: n.Title, Rule: n.Rule, Target: "team-memories"})
						}
					}
					var ids []string
					for _, f := range fresh {
						byID[string(f.ID)] = f
						ids = append(ids, string(f.ID))
					}
					logIDs = trimLog(append(logIDs, ids), 20)
				}
			}(idxs)
		}
		wg.Wait()
	}
}
