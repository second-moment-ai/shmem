package benchmarks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// TestRejudgeExisting re-scores an existing per-model study result file using
// the CURRENT judge prompt/logic (buildJudgePrompt + llmJudgeAnswer), without
// re-running any QA calls. Useful for measuring the effect of a judge-prompt
// change (or a different judge model) against already-generated answers, at
// near-zero cost — only questions that don't already resolve via
// quickJudgeMatch trigger a fresh judge call.
//
// Usage:
//
//	REJUDGE_INPUT=path/to/model.json REJUDGE_OUTPUT=path/to/model.rejudged.json \
//	  go test -v -timeout 0 ./benchmarks/ -run TestRejudgeExisting
//
// Optional judge override (default: anthropic / judgeModel, matching the
// harness's normal judge):
//
//	REJUDGE_JUDGE_PROVIDER=openai REJUDGE_JUDGE_MODEL=gpt-4o-2024-08-06 \
//	  REJUDGE_JUDGE_API_KEY=OPENAI_API_KEY ...
func TestRejudgeExisting(t *testing.T) {
	inPath := os.Getenv("REJUDGE_INPUT")
	outPath := os.Getenv("REJUDGE_OUTPUT")
	if inPath == "" || outPath == "" {
		t.Skip("set REJUDGE_INPUT and REJUDGE_OUTPUT to use this tool")
	}

	data, err := os.ReadFile(inPath)
	if err != nil {
		t.Fatalf("read %s: %v", inPath, err)
	}
	var result StudyModelResult
	if err := json.Unmarshal(data, &result); err != nil {
		t.Fatalf("parse %s: %v", inPath, err)
	}

	// Question text isn't stored in the per-question result, only in the
	// dataset — look it up by ID.
	items := loadLongMemEval(t)
	qtext := make(map[string]string, len(items))
	for _, item := range items {
		qtext[item.QuestionID] = item.Question
	}

	judgeProvider := os.Getenv("REJUDGE_JUDGE_PROVIDER")
	if judgeProvider == "" {
		judgeProvider = "anthropic"
	}
	// Named judgeModelOverride (not judgeModel) so it doesn't shadow the
	// package-level judgeModel constant used by the live harness's default.
	judgeModelOverride := os.Getenv("REJUDGE_JUDGE_MODEL")
	if judgeModelOverride == "" {
		judgeModelOverride = judgeModel
	}
	var judgeAPIKey string
	if keyEnv := os.Getenv("REJUDGE_JUDGE_API_KEY"); keyEnv != "" {
		judgeAPIKey = os.Getenv(keyEnv)
	}

	judgeLLM, err := llm.NewLLM(llm.ProviderConfig{
		Provider:  judgeProvider,
		Model:     judgeModelOverride,
		APIKey:    judgeAPIKey,
		MaxTokens: 1024, // as in the live harness: 512 starves a reasoning judge into empty verdicts
	})
	if err != nil {
		t.Fatalf("create judge LLM (%s/%s): %v", judgeProvider, judgeModelOverride, err)
	}
	t.Logf("Judge: %s/%s", judgeProvider, judgeModelOverride)
	preflightJudge(t, judgeLLM)

	flipped := 0
	correct := 0
	fallbacks := 0
	byType := make(map[string]*StudyTypeResult)
	for i := range result.PerQuestion {
		q := &result.PerQuestion[i]
		wasCorrect := q.QACorrect

		ok, explanation, latencyMs := llmJudgeAnswer(qtext[q.QuestionID], q.GeneratedAnswer, q.GroundTruth, judgeLLM, q.QuestionType)
		q.QACorrect = ok
		q.JudgeLatencyMs = latencyMs
		q.JudgeFallback = isJudgeFallback(explanation)
		// A failed judge call falls back to substring matching, which is
		// exactly the scoring a rejudge is usually run to replace.
		if isJudgeFallback(explanation) {
			fallbacks++
			t.Logf("  [%s] %s: judge call failed, scored by string match: %s", q.QuestionType, q.QuestionID, explanation)
		}

		if ok != wasCorrect {
			flipped++
			t.Logf("  [%s] %s: %v -> %v", q.QuestionType, q.QuestionID, wasCorrect, ok)
		}
		if ok {
			correct++
		}

		bt := byType[q.QuestionType]
		if bt == nil {
			bt = &StudyTypeResult{}
			byType[q.QuestionType] = bt
		}
		bt.Count++
		if ok {
			bt.Accuracy++
		}
	}
	for _, bt := range byType {
		bt.Accuracy /= float64(bt.Count)
	}
	finalByType := make(map[string]StudyTypeResult, len(byType))
	for k, v := range byType {
		finalByType[k] = *v
	}
	result.ByType = finalByType
	result.OverallAccuracy = float64(correct) / float64(len(result.PerQuestion))

	t.Logf("Rejudged %s: %d/%d correct (%.1f%%), %d flipped -> %s",
		inPath, correct, len(result.PerQuestion), result.OverallAccuracy*100, flipped, outPath)

	out, err := json.MarshalIndent(result, "", "  ")
	if err != nil {
		t.Fatalf("marshal result: %v", err)
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0755); err != nil {
		t.Fatalf("mkdir output dir: %v", err)
	}
	if err := os.WriteFile(outPath, out, 0644); err != nil {
		t.Fatalf("write %s: %v", outPath, err)
	}
	if fallbacks > 0 {
		t.Errorf("%d of %d answers were scored by string match after a failed judge call; rerun before trusting %s",
			fallbacks, len(result.PerQuestion), outPath)
	}
}
