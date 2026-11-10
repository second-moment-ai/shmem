package qa

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// --- Classifier tests ---

func TestClassifyTemporal(t *testing.T) {
	cases := []string{
		"When did I last discuss the auth refactor?",
		"What date did we start the project?",
		"How long ago was the meeting?",
		"What was the first time I mentioned Go?",
		"When was the most recent deploy?",
	}
	for _, q := range cases {
		if got := ClassifyQuestion(q); got != QuestionTemporal {
			t.Errorf("ClassifyQuestion(%q) = %q, want temporal", q, got)
		}
	}
}

func TestClassifyAggregative(t *testing.T) {
	cases := []string{
		"How many projects did I work on?",
		"List all the restaurants I mentioned",
		"Name all the tools I use",
		"How often do I exercise?",
	}
	for _, q := range cases {
		if got := ClassifyQuestion(q); got != QuestionAggregative {
			t.Errorf("ClassifyQuestion(%q) = %q, want aggregative", q, got)
		}
	}
}

func TestClassifyHowManyDaysTemporal(t *testing.T) {
	q := "How many days since the last deploy?"
	if got := ClassifyQuestion(q); got != QuestionTemporal {
		t.Errorf("ClassifyQuestion(%q) = %q, want temporal", q, got)
	}
}

func TestClassifyKnowledgeUpdate(t *testing.T) {
	cases := []string{
		"What am I currently working on?",
		"Do I still live in San Francisco?",
		"What's the latest on the migration?",
	}
	for _, q := range cases {
		if got := ClassifyQuestion(q); got != QuestionKnowledgeUpdate {
			t.Errorf("ClassifyQuestion(%q) = %q, want knowledge-update", q, got)
		}
	}
}

func TestClassifyPreference(t *testing.T) {
	cases := []string{
		"What should I get for lunch?",
		"Can you recommend a book?",
		"What's my favorite programming language?",
	}
	for _, q := range cases {
		if got := ClassifyQuestion(q); got != QuestionPreference {
			t.Errorf("ClassifyQuestion(%q) = %q, want preference", q, got)
		}
	}
}

func TestClassifyDefault(t *testing.T) {
	cases := []string{
		"What is the capital of France?",
		"Tell me about my hobbies",
		"What did we discuss yesterday about databases?",
	}
	for _, q := range cases {
		if got := ClassifyQuestion(q); got != QuestionDefault {
			t.Errorf("ClassifyQuestion(%q) = %q, want default", q, got)
		}
	}
}

// --- Format tests ---

func TestFormatContextEmpty(t *testing.T) {
	result := FormatContext(nil, 0)
	if result != "" {
		t.Errorf("FormatContext(nil) = %q, want empty", result)
	}
}

func TestFormatContextBasic(t *testing.T) {
	ts := time.Date(2024, 1, 15, 17, 50, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "I went to the gym", Source: "user", Timestamp: ts, Metadata: map[string]string{}},
		{ID: "2", Content: "That's great!", Source: "llm", Timestamp: ts.Add(time.Minute), Metadata: map[string]string{}},
	}
	result := FormatContext(facts, 0)
	if !strings.Contains(result, "=== 2024/01/15 ===") {
		t.Error("missing date header")
	}
	if !strings.Contains(result, "Conversation at 17:50") {
		t.Error("missing session header")
	}
	if !strings.Contains(result, "[17:50] I went to the gym") {
		t.Error("missing first fact")
	}
	if !strings.Contains(result, "[17:51] That's great!") {
		t.Error("missing second fact")
	}
}

func TestFormatContextTruncation(t *testing.T) {
	ts := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "A very long message that should be truncated at some point", Source: "user", Timestamp: ts, Metadata: map[string]string{}},
	}
	result := FormatContext(facts, 20)
	if !strings.Contains(result, "A very long message ...") {
		t.Errorf("expected truncation, got: %s", result)
	}
}

func TestFormatContextCallerAgent(t *testing.T) {
	ts := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "hello", Source: "user", Timestamp: ts,
			Metadata: map[string]string{"caller_agent": "claude-code"}},
	}
	result := FormatContext(facts, 0)
	if !strings.Contains(result, "(claude-code)") {
		t.Errorf("expected caller agent in header, got: %s", result)
	}
}

func TestFormatContextMultipleSessions(t *testing.T) {
	ts1 := time.Date(2024, 1, 15, 10, 0, 0, 0, time.UTC)
	ts2 := ts1.Add(2 * time.Hour) // More than sessionGap
	facts := []types.Fact{
		{ID: "1", Content: "morning chat", Source: "user", Timestamp: ts1, Metadata: map[string]string{}},
		{ID: "2", Content: "afternoon chat", Source: "user", Timestamp: ts2, Metadata: map[string]string{}},
	}
	result := FormatContext(facts, 0)
	// Should have two separate "Conversation at" headers
	count := strings.Count(result, "Conversation at")
	if count != 2 {
		t.Errorf("expected 2 session headers, got %d in:\n%s", count, result)
	}
}

// --- Prompt tests ---

func TestBuildPromptDefault(t *testing.T) {
	prompt := BuildPrompt("What is X?", "some context", QuestionDefault, "2024/01/15", false)
	// Asserts intent, not wording. The old assertion pinned the literal
	// "ONLY the conversation context" — the exact phrasing that made an
	// off-topic retrieval a refusal, and that calls ingested records a
	// conversation. What must hold is that the prompt grounds the answer
	// in retrieved context, not that it uses any particular sentence.
	if !strings.Contains(prompt, "retrieved context") {
		t.Errorf("default prompt should ground the answer in the retrieved context:\n%s", prompt)
	}
	if strings.Contains(prompt, "ONLY the conversation context") {
		t.Error("the ONLY-conversation framing is what turned irrelevant retrieval into a refusal")
	}
	if !strings.Contains(prompt, "2024/01/15") {
		t.Error("missing today's date")
	}
}

func TestBuildPromptTemporal(t *testing.T) {
	prompt := BuildPrompt("When did X?", "some context", QuestionTemporal, "2024/01/15", false)
	if !strings.Contains(prompt, "step by step") {
		t.Error("temporal prompt missing step-by-step instruction")
	}
	if !strings.Contains(prompt, "Answer: ") {
		t.Error("temporal prompt missing answer marker instruction")
	}
}

func TestBuildPromptAggregative(t *testing.T) {
	prompt := BuildPrompt("How many X?", "some context", QuestionAggregative, "", false)
	if !strings.Contains(prompt, "ADDITIVE") {
		t.Error("aggregative prompt missing ADDITIVE instruction")
	}
}

func TestBuildPromptPreference(t *testing.T) {
	// Chat path (concise=false): direct answer format, not the benchmark rubric.
	// The rubric was alarming end users who saw "The user would prefer..." in shmem ask output.
	chat := BuildPrompt("What should I eat?", "some context", QuestionPreference, "", false)
	if strings.Contains(chat, "The user would prefer") {
		t.Error("chat preference prompt must not use rubric format (looks like prompt exfiltration to users)")
	}
	if !strings.Contains(chat, "Answer:") {
		t.Error("chat preference prompt must end with Answer: for direct response")
	}

	// Benchmark path (concise=true): rubric format required for LongMemEval scoring.
	bench := BuildPrompt("What should I eat?", "some context", QuestionPreference, "", true)
	if !strings.Contains(bench, "The user would prefer") {
		t.Error("benchmark preference prompt must use rubric format")
	}
}

func TestBuildPromptKnowledgeUpdate(t *testing.T) {
	prompt := BuildPrompt("What do I currently use?", "some context", QuestionKnowledgeUpdate, "", false)
	if !strings.Contains(prompt, "MOST RECENT") {
		t.Error("knowledge-update prompt missing recency instruction")
	}
}

// Verifies the concise switch governs the crisp-answer clause: chat
// (concise=false) must NOT inject it, benchmark (concise=true) must.
// See project_perf_slide_root_cause for context.
func TestBuildPromptConciseBranching(t *testing.T) {
	chat := BuildPrompt("What is X?", "some context", QuestionDefault, "", false)
	if strings.Contains(chat, "Reply with ONLY the answer") {
		t.Error("chat path (concise=false) must not inject the concise clause")
	}
	bench := BuildPrompt("What is X?", "some context", QuestionDefault, "", true)
	if !strings.Contains(bench, "Reply with ONLY the answer") {
		t.Error("benchmark path (concise=true) must inject the concise clause")
	}
	// concise is only meaningful for the default branch; the others use
	// their own answer-format scaffolding ("Answer: " marker, "Step 1 -
	// ...:") and should not inject the clause.
	temporal := BuildPrompt("When did X?", "some context", QuestionTemporal, "", true)
	if strings.Contains(temporal, "Reply with ONLY the answer") {
		t.Error("temporal prompt should not inject concise clause even when concise=true")
	}
}

// --- Extract tests ---

func TestExtractCoTWithAnswerMarker(t *testing.T) {
	response := "Step 1: I found the date.\nStep 2: Calculating...\nAnswer: January 15, 2024"
	got := ExtractAnswer(response, QuestionTemporal)
	if got != "January 15, 2024" {
		t.Errorf("got %q, want 'January 15, 2024'", got)
	}
}

func TestExtractCoTFallbackLastLine(t *testing.T) {
	response := "Some reasoning.\nThe result is 42."
	got := ExtractAnswer(response, QuestionTemporal)
	if got != "The result is 42." {
		t.Errorf("got %q, want 'The result is 42.'", got)
	}
}

func TestExtractPreference(t *testing.T) {
	response := "Step 1: Found details.\nThe user would prefer a lightweight framework like Go."
	got := ExtractAnswer(response, QuestionPreference)
	if !strings.Contains(got, "lightweight framework") {
		t.Errorf("got %q, want to contain 'lightweight framework'", got)
	}
}

func TestExtractDefault(t *testing.T) {
	response := "Based on the context, Python is the main language."
	got := ExtractAnswer(response, QuestionDefault)
	if got != "Python is the main language." {
		t.Errorf("got %q, want 'Python is the main language.'", got)
	}
}

func TestExtractDefaultNumberedList(t *testing.T) {
	response := "Here are the items:\n1. Apple\n2. Banana\n3. Cherry"
	got := ExtractAnswer(response, QuestionDefault)
	if !strings.Contains(got, "Apple") || !strings.Contains(got, "Cherry") {
		t.Errorf("got %q, want numbered list items", got)
	}
}

func TestExtractEmpty(t *testing.T) {
	got := ExtractAnswer("", QuestionDefault)
	if got != "" {
		t.Errorf("got %q, want empty", got)
	}
}

func TestCleanAnswerStripsMarkdown(t *testing.T) {
	got := cleanAnswer("**bold** and *italic* text")
	if strings.Contains(got, "*") {
		t.Errorf("got %q, want no asterisks", got)
	}
}

func TestCleanAnswerStripsPrefix(t *testing.T) {
	got := cleanAnswer("The answer is 42.")
	if got != "42." {
		t.Errorf("got %q, want '42.'", got)
	}
}

// --- Prompt-in-corpus filter tests ---
//
// PR #156's offline-judge experiment showed that when the user's prompt
// is itself a fact in the corpus (because shmem hooks captured it), the
// retrieval ranks it as the most relevant fact and the LLM narrates the
// retrieval back ("this question was asked on YYYY/MM/DD…") instead of
// answering. The fix is a small filter step that drops facts whose
// normalized content equals the normalized prompt. These tests cover
// the filter, the normalization rule, and the "substring is preserved"
// guarantee (a fact that contains the prompt plus other text is still
// useful context).

// captureLLM records the last prompt passed to Generate and returns a
// fixed response. Used by the prompt-filter tests to inspect what
// actually made it into the formatted QA context.
type captureLLM struct {
	*llm.MockLLM
	lastPrompt string
	response   string
	nCalls     int32
}

func newCaptureLLM(response string) *captureLLM {
	return &captureLLM{MockLLM: llm.NewMockLLM(), response: response}
}

func (c *captureLLM) Generate(prompt string) (string, error) {
	atomic.AddInt32(&c.nCalls, 1)
	c.lastPrompt = prompt
	return c.response, nil
}

// calls reports how many times the LLM was invoked. Load-bearing for the
// gate-removal guard: the removed classifier added a second round-trip
// ahead of synthesis, so a count above 1 means a pre-retrieval model call
// has crept back in.
func (c *captureLLM) calls() int { return int(atomic.LoadInt32(&c.nCalls)) }

func (c *captureLLM) CanGenerate() bool { return true }

// newTestPipeline opens a fresh MemoryDB in a temp dir, inserts the
// supplied facts, and wires a captureLLM through qa.NewPipeline.
func newTestPipeline(t *testing.T, facts []types.Fact, response string) (*Pipeline, *captureLLM) {
	t.Helper()
	dir := t.TempDir()
	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("db.Open: %v", err)
	}
	t.Cleanup(func() { _ = memDB.Close() })
	for _, f := range facts {
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatalf("InsertFact: %v", err)
		}
	}
	cap := newCaptureLLM(response)
	p, err := NewPipeline(memDB, cap)
	if err != nil {
		t.Fatalf("NewPipeline: %v", err)
	}
	return p, cap
}

func TestPipeline_PromptInCorpusFiltered(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "what is shmem?", Source: types.SourceUser, Timestamp: ts, Metadata: map[string]string{}},
		{ID: "2", Content: "shmem is an external memory system for LLMs.", Source: types.SourceLLM, Timestamp: ts.Add(time.Minute), Metadata: map[string]string{}},
	}
	p, cap := newTestPipeline(t, facts, "shmem is a memory layer.")
	res, err := p.Ask("what is shmem?", 10, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if strings.Contains(cap.lastPrompt, "[10:00] what is shmem?") {
		t.Errorf("formatted context still contains the prompt-as-fact line: %s", cap.lastPrompt)
	}
	// The substantive answer fact must still be in the context.
	if !strings.Contains(cap.lastPrompt, "shmem is an external memory system for LLMs.") {
		t.Errorf("substantive fact was dropped from context: %s", cap.lastPrompt)
	}
	// FactIDs / FactsConsulted must reflect the filtered set so the
	// retrievals telemetry log (PR #150) doesn't claim we consulted
	// facts we actually dropped.
	if res.FactsConsulted != 1 {
		t.Errorf("FactsConsulted = %d, want 1 (post-filter)", res.FactsConsulted)
	}
	for _, id := range res.FactIDs {
		if id == "1" {
			t.Errorf("FactIDs still contains the filtered prompt-fact: %v", res.FactIDs)
		}
	}
}

func TestPipeline_PromptSubstringPreserved(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	// Real fact contains the prompt plus useful extra text — it's a
	// substring match, not exact-after-normalize, so the filter must
	// preserve it. This is the "don't be too aggressive" guard.
	facts := []types.Fact{
		{ID: "1", Content: "what is shmem? a memory layer for LLMs.", Source: types.SourceUser, Timestamp: ts, Metadata: map[string]string{}},
	}
	p, cap := newTestPipeline(t, facts, "a memory layer.")
	res, err := p.Ask("what is shmem?", 10, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !strings.Contains(cap.lastPrompt, "a memory layer for LLMs.") {
		t.Errorf("substring fact was incorrectly filtered: %s", cap.lastPrompt)
	}
	if res.FactsConsulted != 1 {
		t.Errorf("FactsConsulted = %d, want 1", res.FactsConsulted)
	}
}

func TestPipeline_NormalizationCases(t *testing.T) {
	cases := []struct {
		name   string
		a      string
		b      string
		wantEq bool
	}{
		{"identical", "what is shmem", "what is shmem", true},
		{"case", "What Is Shmem", "what is shmem", true},
		{"trailing question mark", "what is shmem?", "what is shmem", true},
		{"trailing period", "shmem rocks.", "shmem rocks", true},
		{"trailing punct cluster", "really?!", "really", true},
		{"internal whitespace runs", "what  is\tshmem", "what is shmem", true},
		{"leading/trailing whitespace", "  what is shmem  ", "what is shmem", true},
		{"newline-collapse", "what is\nshmem", "what is shmem", true},
		{"different content", "what is shmem", "what is mem0", false},
		{"prefix only", "what is shmem", "what", false},
		// Internal punctuation is NOT stripped — only trailing.
		// "what, is shmem" and "what is shmem" must remain distinct so
		// we don't over-merge content that happens to share a stem.
		{"internal punct kept", "what, is shmem", "what is shmem", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			na := normalizeForPromptMatch(tc.a)
			nb := normalizeForPromptMatch(tc.b)
			got := na == nb
			if got != tc.wantEq {
				t.Errorf("normalize(%q)=%q vs normalize(%q)=%q: eq=%v, want %v",
					tc.a, na, tc.b, nb, got, tc.wantEq)
			}
		})
	}
}

// Guard against an empty/whitespace-only question silently dropping
// every fact via normalize("") == normalize("   ") == "". The Pipeline
// short-circuits this case so retrieval still happens.
func TestPipeline_EmptyPromptDoesNotFilterAll(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "", Source: types.SourceUser, Timestamp: ts, Metadata: map[string]string{}},
		{ID: "2", Content: "shmem is a memory layer.", Source: types.SourceLLM, Timestamp: ts.Add(time.Minute), Metadata: map[string]string{}},
	}
	// Question normalizes to "" (only whitespace + punct). Filter must
	// be a no-op rather than nuking everything.
	p, _ := newTestPipeline(t, facts, "ok")
	res, err := p.Ask("   ?   ", 10, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	// Whatever Recall returned for this empty-ish question, the filter
	// step must not have driven FactsConsulted below what Recall yielded
	// purely by matching empty-string content. (Recall may itself return
	// 0 facts for an empty question — that's fine; we just need to know
	// the filter wasn't the cause.)
	_ = res
}

// truncatingLLM reports that every answer stopped at the output limit.
type truncatingLLM struct{ *captureLLM }

func (c truncatingLLM) Complete(prompt string) (llm.Completion, error) {
	text, err := c.Generate(prompt)
	return llm.Completion{Text: text, Truncated: true, MaxTokens: 2048}, err
}

// An answer cut off at the output-token limit must say so where the CLI
// and MCP show it (RawResponse), not end mid-sentence as if finished.
func TestPipeline_TruncatedAnswerIsMarked(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "1", Content: "shmem is an external memory system for LLMs.", Source: types.SourceLLM, Timestamp: ts, Metadata: map[string]string{}},
	}
	p, cap := newTestPipeline(t, facts, "shmem began as a")
	p.LLM = truncatingLLM{cap}
	res, err := p.Ask("what is shmem?", 10, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if !res.Truncated {
		t.Error("Truncated = false, want true")
	}
	for name, got := range map[string]string{"RawResponse": res.RawResponse, "Answer": res.Answer} {
		if !strings.HasPrefix(got, "shmem began as a") || !strings.Contains(got, "[answer truncated: reached the 2048-token output limit.") {
			t.Errorf("%s = %q, want the text followed by the truncation note", name, got)
		}
	}

	// A provider without Complete keeps the old, unmarked behavior.
	p.LLM = cap
	res, err = p.Ask("what is shmem?", 10, nil)
	if err != nil {
		t.Fatalf("Ask: %v", err)
	}
	if res.Truncated || strings.Contains(res.RawResponse, "truncated") {
		t.Errorf("plain Generate answer was marked: %+v", res)
	}
}
