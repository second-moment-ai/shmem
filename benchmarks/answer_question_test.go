package benchmarks

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// A model that spends its whole output budget without answering has given
// its answer: an empty one. It must be scored, not dropped like an outage,
// or the question leaves the denominator and accuracy goes up.
func TestAnswerQuestion_OutputBudgetExhaustedIsScoredEmpty(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	qaLLM, err := llm.NewOpenAILLM("reasoner", srv.URL, "sk-test", 100)
	if err != nil {
		t.Fatal(err)
	}
	answer, _, err := answerQuestion("What did I buy?", nil, qaLLM, "single-session-user", "2026/01/01")
	if err != nil {
		t.Fatalf("want a scored empty answer, got error %v", err)
	}
	if answer != "" {
		t.Errorf("answer = %q, want empty", answer)
	}
}

// The trace has to tell that empty answer apart from a model that answered
// nothing, so runQA says why the answer is empty.
func TestRunQA_OutputBudgetExhaustedIsNoted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":""},"finish_reason":"length"}]}`))
	}))
	defer srv.Close()

	qaLLM, err := llm.NewOpenAILLM("reasoner", srv.URL, "sk-test", 100)
	if err != nil {
		t.Fatal(err)
	}
	out, err := runQA("What did I buy?", nil, qaLLM, "single-session-user", "2026/01/01")
	if err != nil {
		t.Fatalf("want a scored empty answer, got error %v", err)
	}
	if out.Answer != "" || out.Note != qaNoteBudgetExhausted {
		t.Errorf("answer = %q, note = %q; want empty answer noted %q", out.Answer, out.Note, qaNoteBudgetExhausted)
	}
	tr := &questionTrace{}
	tr.recordQA(out, err)
	if tr.QANote != qaNoteBudgetExhausted {
		t.Errorf("trace qa_note = %q, want %q", tr.QANote, qaNoteBudgetExhausted)
	}
}
