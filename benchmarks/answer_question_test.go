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
