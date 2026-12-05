package benchmarks

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// fieldsAllowedEmpty are the questionTrace fields that legitimately stay zero
// on a successful, fully-recorded, non-batch trace.
var fieldsAllowedEmpty = map[string]string{
	"QAError":         "set only when the QA call failed",
	"QANote":          "set only when an empty answer was scored, e.g. output budget exhausted",
	"ClassifiedType":  "set only on the ask arm; the other arms prompt with the gold type",
	"Classifier":      "set only on the ask arm, with ClassifiedType",
	"TimeFiltered":    "set only on the ask arm, when Ask's time-filtered recall answered",
	"Tokens.QAInput":  "billed counts exist only on the Anthropic batch path",
	"Tokens.QAOutput": "billed counts exist only on the Anthropic batch path",
	// Upstream and Superseded are mutually exclusive by construction:
	// Superseded is set only when Upstream is empty.
	"Corpus.Superseded": "mutually exclusive with Corpus.Upstream; empty for a current corpus",
	// The compiled defaults have no file and override nothing.
	"PromptSet.Source":     "the prompt file's base name; empty under the compiled defaults",
	"PromptSet.Digest":     "this branch has no prompt-file loader; empty means the compiled defaults",
	"PromptSet.Overridden": "keys differing from the compiled defaults; empty under the defaults",
}

// TestQuestionTraceIsFullyPopulated is the anti-drift device.
//
// All three execution paths now funnel through newQuestionTrace /
// recordRetrieval / recordQA / recordJudge, but nothing in the type system
// says so: a field added to questionTrace and filled by only one path would
// produce traces that silently disagree about what they contain. That is
// exactly the shape of the budget bug this branch already fixed -- a helper
// only one of four call sites used.
//
// So: build a trace the way the recorders do, then reflect over every field
// and require it to be populated unless it is on the allow-list above. A new
// field fails this test until it is either filled or justified.
func TestQuestionTraceIsFullyPopulated(t *testing.T) {
	item := longMemEvalItem{
		QuestionID:         "q-trace-1",
		QuestionType:       "multi-session",
		Question:           "When did we move the deploy?",
		Answer:             []byte(`"Thursday"`),
		QuestionDate:       "2026/01/15 (Thu) 09:00",
		HaystackSessionIDs: []string{"s-1", "s-2"},
		AnswerSessionIDs:   []string{"s-1"},
		HaystackSessions: [][]lmeTurn{
			{{Role: "user", Content: "we moved the deploy to Thursday", HasAnswer: true}},
			{{Role: "user", Content: "lunch was fine"}},
		},
		HaystackDates: []string{"2026/01/10 (Sat) 10:00", "2026/01/11 (Sun) 10:00"},
	}

	run := traceRun{
		Corpus:           corpusInfo{Name: "longmemeval_s_cleaned.json", Digest: "deadbeefcafe", Bytes: 1, Questions: 1, Sessions: 2, Turns: 2, Upstream: "longmemeval_s_cleaned"},
		Model:            "claude-opus-5",
		ModelID:          "claude-opus-5",
		Provider:         "anthropic",
		JudgeModel:       judgeModel,
		ExecutionPath:    "sequential",
		ArmMode:          "retrieval",
		Chronological:    true,
		ChatPrompt:       true,
		NoTimeFilter:     true,
		BudgetMode:       "lean",
		ScoreCombination: "rrf",
		FilterDigest:     "abc123def456",
		StartedAt:        time.Now().Format(time.RFC3339),
		PromptSet:        activePromptInfo(),
	}

	tr := newQuestionTrace(run, item, 55)
	tr.recordRetrieval(item,
		[]types.Fact{{
			ID:        "f1",
			Content:   "[user] we moved the deploy to Thursday",
			Timestamp: time.Now(),
			Metadata:  map[string]string{"session_id": "s-1", "turn_idx": "0"},
		}},
		[]float64{0.87},
		1.0, 4.2,
	)
	tr.recordQA(qaOutcome{
		Prompt:    "CONTEXT\n\nQ: When did we move the deploy?",
		Raw:       "ANSWER: Thursday",
		Answer:    "Thursday",
		LatencyMs: 1200,
	}, nil)
	tr.recordJudge(judgeOutcome{
		Correct:   true,
		Prompt:    "judge prompt",
		Raw:       `{"correct": true, "explanation": "same day"}`,
		Rationale: "same day",
		Source:    "llm",
		LatencyMs: 300,
	})

	var missing []string
	walkTraceFields(reflect.ValueOf(*tr), "", func(path string, v reflect.Value) {
		if _, ok := fieldsAllowedEmpty[path]; ok {
			return
		}
		if v.IsZero() {
			missing = append(missing, path)
		}
	})

	if len(missing) > 0 {
		t.Errorf("questionTrace fields left empty after all three recorders ran:\n  %s\n"+
			"Either populate them in EVERY execution path, or add them to fieldsAllowedEmpty with a reason.",
			strings.Join(missing, "\n  "))
	}
}

// walkTraceFields visits scalar fields, descending one level into structs.
func walkTraceFields(v reflect.Value, prefix string, visit func(string, reflect.Value)) {
	tv := v.Type()
	for i := 0; i < v.NumField(); i++ {
		f := tv.Field(i)
		name := f.Name
		if prefix != "" {
			name = prefix + "." + f.Name
		}
		fv := v.Field(i)
		if fv.Kind() == reflect.Struct && f.Type != reflect.TypeOf(time.Time{}) {
			walkTraceFields(fv, name, visit)
			continue
		}
		visit(name, fv)
	}
}

// A trace must survive a round trip, or the viewer cannot read it.
func TestQuestionTraceRoundTrips(t *testing.T) {
	tr := &questionTrace{
		SchemaVersion: questionTraceSchema,
		Status:        "complete",
		QuestionID:    "q1",
		Facts:         []traceFact{{Rank: 1, Score: 0.5, ScoreKnown: true, SessionID: "s-1", GoldTurn: true}},
	}
	data, err := json.Marshal(tr)
	if err != nil {
		t.Fatal(err)
	}
	var back questionTrace
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Facts[0].Score != 0.5 || !back.Facts[0].ScoreKnown || !back.Facts[0].GoldTurn {
		t.Errorf("fact fields did not survive the round trip: %+v", back.Facts[0])
	}
}

// A nil *questionTrace and a nil *traceWriter must be usable, because every
// call site relies on that instead of branching.
func TestNilTraceIsSafe(t *testing.T) {
	var tr *questionTrace
	tr.recordRetrieval(longMemEvalItem{}, nil, nil, 0, 0)
	tr.recordQA(qaOutcome{}, nil)
	tr.recordJudge(judgeOutcome{})
	tr.recordBatchUsage(1, 2)

	var tw *traceWriter
	if tw.enabled() {
		t.Error("a nil traceWriter must report itself disabled")
	}
	tw.write(t, tr)
	tw.writeRunManifest(t, traceRun{})
}

func TestNewTraceWriterOffWhenUnset(t *testing.T) {
	t.Setenv("SHMEM_BENCH_TRACE_DIR", "")
	if tw := newTraceWriter(t, "m", nil); tw != nil {
		t.Error("tracing must be off unless SHMEM_BENCH_TRACE_DIR is set")
	}
}

func TestTraceWriterWritesOneFilePerQuestion(t *testing.T) {
	dir := t.TempDir()
	tw := &traceWriter{dir: dir, model: "claude-opus-5"}
	tw.write(t, &questionTrace{QuestionID: "gpt4_2655b836", Status: "complete"})

	path := filepath.Join(dir, "claude-opus-5", "gpt4_2655b836.json")
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("want a trace at %s: %v", path, err)
	}
	// No .tmp left behind: a torn write must be absent, not half-readable.
	entries, _ := os.ReadDir(filepath.Join(dir, "claude-opus-5"))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("temp file %s survived the write", e.Name())
		}
	}
}

func TestSafeFileNameCannotEscape(t *testing.T) {
	for _, id := range []string{"../../etc/passwd", "a/b", "..", ""} {
		got := safeFileName(id)
		if strings.ContainsAny(got, `/\`) || got == ".." || got == "" {
			t.Errorf("safeFileName(%q) = %q, which can escape the trace dir", id, got)
		}
	}
}

func TestTraceMaxDefaults(t *testing.T) {
	t.Setenv("SHMEM_BENCH_TRACE_MAX", "")
	if got := traceMax(t); got != defaultTraceMax {
		t.Errorf("traceMax() = %d, want %d", got, defaultTraceMax)
	}
	t.Setenv("SHMEM_BENCH_TRACE_MAX", "7")
	if got := traceMax(t); got != 7 {
		t.Errorf("traceMax() = %d, want 7", got)
	}
}

func TestInResultsTreeDetectsCommittedTree(t *testing.T) {
	if !inResultsTree("results/scratch") {
		t.Error("results/scratch is inside the committed results tree")
	}
	if inResultsTree(t.TempDir()) {
		t.Error("a temp dir is not inside the results tree")
	}
}
