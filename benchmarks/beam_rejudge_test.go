package benchmarks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// TestBEAMRejudgeFullDefault regrades a finished BEAM ask run as if the
// default answer extraction had returned the whole reply. No reader call is
// made: a question of the default or knowledge-update type whose stored
// raw_response differs from its answer is judged again on the raw response;
// every other question is copied unchanged.
//
//	BEAM_REJUDGE_IN=<dir of per-conversation results> BEAM_REJUDGE_OUT=<dir> \
//	  go test -tags sqlite_fts5 -timeout 0 ./benchmarks/ -run TestBEAMRejudgeFullDefault
func TestBEAMRejudgeFullDefault(t *testing.T) {
	in, out := os.Getenv("BEAM_REJUDGE_IN"), os.Getenv("BEAM_REJUDGE_OUT")
	if in == "" || out == "" {
		t.Skip("set BEAM_REJUDGE_IN and BEAM_REJUDGE_OUT")
	}
	done := installUsageMeter(t, "beam-rejudge-full-default")
	judgeProvider := beamEnv("BEAM_JUDGE_PROVIDER", "anthropic")
	judgeLLM, err := llm.NewLLM(llm.ProviderConfig{Provider: judgeProvider, Model: beamEnv("BEAM_JUDGE_MODEL", judgeModel), MaxTokens: 2048})
	if err != nil {
		t.Fatalf("judge: %v", err)
	}
	files, _ := filepath.Glob(filepath.Join(in, "[0-9]*.json"))
	if len(files) == 0 {
		t.Fatalf("no results in %s", in)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	var stats beamJudgeStats
	judgeParallel := beamEnvInt("BEAM_JUDGE_PARALLEL", 6)
	regraded, total := 0, 0
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		var res beamConversationResult
		if err := json.Unmarshal(data, &res); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
		for qi := range res.Questions {
			q := &res.Questions[qi]
			total++
			raw := strings.TrimSpace(q.RawResponse)
			if q.ClassifiedType != "default" && q.ClassifiedType != "knowledge-update" {
				continue
			}
			if raw == "" || raw == strings.TrimSpace(q.Answer) || len(q.Nuggets) == 0 {
				continue
			}
			regraded++
			q.Answer = raw
			rubric := make([]string, len(q.Nuggets))
			for i, n := range q.Nuggets {
				rubric[i] = n.Nugget
			}
			verdicts := make([]beamNuggetVerdict, len(rubric))
			sem := make(chan struct{}, judgeParallel)
			var wg sync.WaitGroup
			for ni, nugget := range rubric {
				wg.Add(1)
				sem <- struct{}{}
				go func(ni int, nugget string) {
					defer wg.Done()
					defer func() { <-sem }()
					verdicts[ni] = beamJudgeNugget(judgeLLM, q.Question, raw, nugget, &stats)
				}(ni, nugget)
			}
			wg.Wait()
			q.Nuggets = verdicts
			q.Unscored = 0
			var scores []float64
			for _, v := range verdicts {
				if v.Score == nil {
					q.Unscored++
					continue
				}
				scores = append(scores, *v.Score)
			}
			q.Score, _ = beamMean(scores)
			if q.Ability == "event_ordering" {
				q.TauB, q.TauMatched, q.TauExtracted = beamEventOrder(judgeLLM, raw, rubric, &stats)
			}
			q.RetrievalArm = "extract-full-default"
		}
		enc, _ := json.MarshalIndent(res, "", " ")
		if err := os.WriteFile(filepath.Join(out, filepath.Base(f)), enc, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	done(total)
	t.Logf("regraded %d of %d questions", regraded, total)
}
