package qa

import (
	"os"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// envClassifier picks the question classifier Ask uses: unset or "regex"
// for ClassifyQuestion, "llm" for one short call to the pipeline's LLM.
// The LLM option exists to compare routing quality; regex is the default.
const envClassifier = "SHMEM_QA_CLASSIFIER"

// Classifier names recorded in Result.Classifier.
const (
	ClassifierRegex = "regex"
	ClassifierLLM   = "llm"
	// ClassifierLLMFallback means the LLM classifier was asked for but its
	// call failed or returned no known label, so the regex answered.
	ClassifierLLMFallback = "llm-fallback-regex"
)

const classifyPrompt = `Classify the question a user asks their memory assistant. Reply with exactly one label and nothing else.

temporal: about when something happened, how long ago, the time between events, or which happened first or in what order.
aggregative: needs several remembered facts combined: a count, total, sum, average, difference, or comparison across occasions.
knowledge-update: about the current or latest value of something that has changed over time (what I have now, so far, most recently).
preference: asks for a recommendation, suggestion or advice that should fit the user's tastes.
default: asks for a single remembered fact.

Question: %s
Label:`

var llmClassCache sync.Map // question text → QuestionType

// classifyLLM asks l for one of the five labels. ok is false when the call
// failed or the reply held no known label; the caller falls back to regex.
// Answers are cached per question text for the life of the process.
func classifyLLM(l llm.LLM, question string) (QuestionType, bool) {
	if v, hit := llmClassCache.Load(question); hit {
		return v.(QuestionType), true
	}
	reply, err := l.Generate(strings.Replace(classifyPrompt, "%s", question, 1))
	if err != nil {
		return "", false
	}
	qt, ok := parseClassLabel(reply)
	if ok {
		llmClassCache.Store(question, qt)
	}
	return qt, ok
}

// parseClassLabel reads the first known label from a reply, tolerating
// case, punctuation and a leading "Label:".
func parseClassLabel(reply string) (QuestionType, bool) {
	r := strings.ToLower(strings.TrimSpace(reply))
	r = strings.TrimPrefix(r, "label:")
	r = strings.Trim(strings.TrimSpace(r), "`*\"'.")
	for _, qt := range []QuestionType{QuestionKnowledgeUpdate, QuestionTemporal, QuestionAggregative, QuestionPreference, QuestionDefault} {
		if strings.HasPrefix(r, string(qt)) {
			return qt, true
		}
	}
	return "", false
}

// classify picks the question type for Ask and names the classifier that
// produced it. Self-questions are always the regex's call: they change
// retrieval, not just the prompt, and the five labels do not cover them.
func (p *Pipeline) classify(question string) (QuestionType, string) {
	regex := ClassifyQuestion(question)
	if os.Getenv(envClassifier) != ClassifierLLM || regex == QuestionSelf {
		return regex, ClassifierRegex
	}
	if qt, ok := classifyLLM(p.LLM, question); ok {
		return qt, ClassifierLLM
	}
	return regex, ClassifierLLMFallback
}
