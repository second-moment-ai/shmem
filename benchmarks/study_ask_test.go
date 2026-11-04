package benchmarks

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/qa"
)

func clearArmFlags(t *testing.T) {
	t.Helper()
	for _, k := range []string{"SHMEM_TEST_STUDY_NO_CONTEXT", "SHMEM_TEST_STUDY_FULL_CONTEXT",
		"SHMEM_TEST_STUDY_ASK", "SHMEM_TEST_STUDY_CHRONO", "SHMEM_TEST_STUDY_CHAT_PROMPT",
		"SHMEM_TEST_STUDY_NO_TIME_FILTER", "SHMEM_TEST_STUDY_CONCISE_PROMPT"} {
		t.Setenv(k, "")
	}
}

func TestArmModeAsk(t *testing.T) {
	clearArmFlags(t)
	t.Setenv("SHMEM_TEST_STUDY_ASK", "1")
	if got := armMode(); got != "ask" {
		t.Fatalf("armMode() = %q, want ask", got)
	}
	if err := checkArmFlags([]ModelEntry{{Name: "m", Provider: "anthropic"}}); err != nil {
		t.Fatalf("ask arm alone refused: %v", err)
	}
	if k := comparabilityKey(corpusInfo{Digest: "c"}, nil, armMode(), promptInfo{}); !strings.Contains(k, "+arm:ask") {
		t.Errorf("comparability key %q does not carry the ask arm", k)
	}
}

func TestArmFlagsRefuseCombinations(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		cfg  []ModelEntry
		want string
	}{
		{"ask+no_context", map[string]string{"SHMEM_TEST_STUDY_ASK": "1", "SHMEM_TEST_STUDY_NO_CONTEXT": "1"}, nil, "mutually exclusive"},
		{"ask+full_context", map[string]string{"SHMEM_TEST_STUDY_ASK": "1", "SHMEM_TEST_STUDY_FULL_CONTEXT": "1"}, nil, "mutually exclusive"},
		{"no+full", map[string]string{"SHMEM_TEST_STUDY_NO_CONTEXT": "1", "SHMEM_TEST_STUDY_FULL_CONTEXT": "1"}, nil, "mutually exclusive"},
		{"ask+chrono", map[string]string{"SHMEM_TEST_STUDY_ASK": "1", "SHMEM_TEST_STUDY_CHRONO": "1"}, nil, "CHRONO"},
		{"ask+chat_prompt", map[string]string{"SHMEM_TEST_STUDY_ASK": "1", "SHMEM_TEST_STUDY_CHAT_PROMPT": "1"}, nil, "CHAT_PROMPT"},
		{"no_time_filter without ask", map[string]string{"SHMEM_TEST_STUDY_NO_TIME_FILTER": "1"}, nil, "NO_TIME_FILTER"},
		{"concise_prompt without ask", map[string]string{"SHMEM_TEST_STUDY_CONCISE_PROMPT": "1"}, nil, "CONCISE_PROMPT"},
		{"ask+batch", map[string]string{"SHMEM_TEST_STUDY_ASK": "1"},
			[]ModelEntry{{Name: "haiku", Provider: "anthropic", Batch: true}}, "Batch API"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearArmFlags(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			err := checkArmFlags(c.cfg)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("checkArmFlags = %v, want an error mentioning %q", err, c.want)
			}
		})
	}
}

// fixedReader is a generating mock: it answers every prompt with one string
// and remembers the prompt.
type fixedReader struct {
	*llm.MockLLM
	reply  string
	prompt string
}

func (f *fixedReader) Generate(p string) (string, error) { f.prompt = p; return f.reply, nil }
func (f *fixedReader) CanGenerate() bool                 { return true }

// TestAskArmRecordsTypes runs the ask arm's per-question step against a real
// store and a mock reader, and checks the trace and the outcome carry both
// the classifier's verdict and the gold label, plus the prompt Ask sent.
func TestAskArmRecordsTypes(t *testing.T) {
	clearArmFlags(t)
	t.Setenv("SHMEM_QA_MAX_FACTS", "")
	t.Setenv("SHMEM_QA_CLASSIFIER", "")
	item := longMemEvalItem{
		QuestionID:         "q-ask-1",
		QuestionType:       "multi-session",
		Question:           "How many bikes do I own?",
		Answer:             []byte(`"3"`),
		QuestionDate:       "2023/05/30 (Tue) 10:00",
		HaystackSessionIDs: []string{"s-1", "s-2"},
		AnswerSessionIDs:   []string{"s-1"},
		HaystackSessions: [][]lmeTurn{
			{{Role: "user", Content: "I own three bikes: a road bike, a gravel bike and a commuter.", HasAnswer: true}},
			{{Role: "user", Content: "lunch was fine"}},
		},
		HaystackDates: []string{"2023/05/20 (Sat) 10:00", "2023/05/21 (Sun) 10:00"},
	}
	memDB, _, _ := buildDBForItem(t, item, t.TempDir())
	defer memDB.Close()

	reader := &fixedReader{MockLLM: llm.NewMockLLM(), reply: "You own three bikes.\nANSWER: 3"}
	a, err := askWithDB(memDB, item, reader)
	if err != nil {
		t.Fatalf("askWithDB: %v", err)
	}
	if a.ClassifiedType != string(qa.ClassifyQuestion(item.Question)) {
		t.Errorf("ClassifiedType = %q, want the classifier's %q", a.ClassifiedType, qa.ClassifyQuestion(item.Question))
	}
	if a.QA.Prompt == "" || a.QA.Prompt != reader.prompt {
		t.Errorf("recorded prompt differs from the one sent")
	}
	if strings.Contains(a.QA.Prompt, "Reply with ONLY the answer") {
		t.Errorf("ask arm sent the concise benchmark prompt, want the chat wording")
	}
	if len(a.Facts) == 0 || a.Recall != 1 {
		t.Errorf("facts=%d recall=%v, want the gold session consulted", len(a.Facts), a.Recall)
	}
	if a.Budget <= 0 {
		t.Errorf("Budget = %d, want the resolved per-type budget", a.Budget)
	}

	tr := newQuestionTrace(traceRun{ArmMode: "ask"}, item, 0)
	tr.recordAsk(item, a)
	tr.recordQA(a.QA, nil)
	if tr.ClassifiedType != a.ClassifiedType || tr.ClassifiedType == "" {
		t.Errorf("trace classified_type = %q", tr.ClassifiedType)
	}
	if a.Classifier != qa.ClassifierRegex || tr.Classifier != a.Classifier {
		t.Errorf("classifier = %q, trace %q, want regex", a.Classifier, tr.Classifier)
	}
	if tr.GoldType != string(mapQuestionType(item.QuestionType)) {
		t.Errorf("trace gold_type = %q", tr.GoldType)
	}
	if tr.Budget != a.Budget || len(tr.Facts) != len(a.Facts) || tr.Facts[0].ScoreKnown {
		t.Errorf("trace budget/facts not filled from Ask: budget=%d facts=%d", tr.Budget, len(tr.Facts))
	}
	if tr.QAPrompt != reader.prompt {
		t.Errorf("trace qa_prompt is not the prompt Ask sent")
	}
}

func TestArmFlagsAllowConcisePromptOnAsk(t *testing.T) {
	clearArmFlags(t)
	t.Setenv("SHMEM_TEST_STUDY_ASK", "1")
	t.Setenv("SHMEM_TEST_STUDY_CONCISE_PROMPT", "1")
	if err := checkArmFlags(nil); err != nil {
		t.Fatalf("ask + concise_prompt refused: %v", err)
	}
}

func TestArmFlagsAllowNoTimeFilterOnAsk(t *testing.T) {
	clearArmFlags(t)
	t.Setenv("SHMEM_TEST_STUDY_ASK", "1")
	t.Setenv("SHMEM_TEST_STUDY_NO_TIME_FILTER", "1")
	if err := checkArmFlags(nil); err != nil {
		t.Fatalf("ask + no_time_filter refused: %v", err)
	}
}
