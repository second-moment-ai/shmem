package qa

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// promptMatrix is every input shape BuildPrompt distinguishes.
func forEachPromptShape(t *testing.T, fn func(t *testing.T, qt QuestionType, concise bool, today string)) {
	t.Helper()
	for _, qt := range allQuestionTypes {
		for _, concise := range []bool{false, true} {
			for _, today := range []string{"", "2026/10/30"} {
				t.Run(fmt.Sprintf("%s/concise=%v/today=%q", qt, concise, today), func(t *testing.T) {
					fn(t, qt, concise, today)
				})
			}
		}
	}
}

const (
	matrixQuestion = "How many plants did I buy, and where is {{context}}?"
	matrixContext  = "[user] I bought 3 ferns. 100% sure. {{question}} %s"
)

func TestPromptSetDefaultsRoundTrip(t *testing.T) {
	data, err := json.Marshal(DefaultPromptSet())
	if err != nil {
		t.Fatal(err)
	}
	ps, err := LoadPromptSet(data)
	if err != nil {
		t.Fatalf("defaults do not load: %v", err)
	}
	if ps.Digest() != DefaultPromptSet().Digest() {
		t.Errorf("digest changed over the round trip: %s vs %s", ps.Digest(), DefaultPromptSet().Digest())
	}
	if got := ps.Overridden(); len(got) != 0 {
		t.Errorf("defaults report overridden keys %v", got)
	}
	forEachPromptShape(t, func(t *testing.T, qt QuestionType, concise bool, today string) {
		want := BuildPrompt(matrixQuestion, matrixContext, qt, today, concise)
		if got := ps.Build(matrixQuestion, matrixContext, qt, today, concise); got != want {
			t.Errorf("round-tripped defaults render differently:\n--- got\n%s\n--- want\n%s", got, want)
		}
	})
}

// The refactor must move no bytes: BuildPrompt over the compiled defaults
// renders exactly what the fmt.Sprintf version rendered.
func TestBuildPromptBytesPinnedToPreRefactor(t *testing.T) {
	forEachPromptShape(t, func(t *testing.T, qt QuestionType, concise bool, today string) {
		want := legacyBuildPrompt(matrixQuestion, matrixContext, qt, today, concise)
		if got := BuildPrompt(matrixQuestion, matrixContext, qt, today, concise); got != want {
			t.Errorf("BuildPrompt drifted from the pre-refactor bytes:\n--- got\n%q\n--- want\n%q", got, want)
		}
	})
}

func TestPromptSetPartialFileFallsBackToDefaults(t *testing.T) {
	ps, err := LoadPromptSet([]byte(`{"schema_version": 1, "name": "short-refusal", "components": {"anti_refusal_clause": "Commit to an answer."}}`))
	if err != nil {
		t.Fatal(err)
	}
	if ps.Name != "short-refusal" {
		t.Errorf("name = %q", ps.Name)
	}
	if len(ps.Components) != len(defaultComponents) {
		t.Errorf("merged set has %d components, want %d", len(ps.Components), len(defaultComponents))
	}
	if got := ps.Overridden(); !reflect.DeepEqual(got, []string{"anti_refusal_clause"}) {
		t.Errorf("Overridden() = %v", got)
	}
	for k, v := range defaultComponents {
		if k != "anti_refusal_clause" && ps.Components[k] != v {
			t.Errorf("%s did not fall back to its default", k)
		}
	}
	out := ps.Build("q?", "ctx", QuestionDefault, "", true)
	if !strings.Contains(out, "Commit to an answer.") || strings.Contains(out, "Not enough information") {
		t.Errorf("override not applied:\n%s", out)
	}
}

func requireLoadError(t *testing.T, file, wantSubstr string) {
	t.Helper()
	_, err := LoadPromptSet([]byte(file))
	if err == nil {
		t.Fatalf("LoadPromptSet accepted %s", file)
	}
	if !strings.Contains(err.Error(), wantSubstr) {
		t.Errorf("error %q does not mention %q", err, wantSubstr)
	}
}

func TestPromptSetRejectsUnknownKey(t *testing.T) {
	requireLoadError(t, `{"schema_version": 1, "components": {"anti_refusal": "x"}}`, `unknown component "anti_refusal"`)
	requireLoadError(t, `{"schema_version": 1, "components": {}, "extra": 1}`, `unknown field "extra"`)
}

func TestPromptSetRejectsWrongSchemaVersion(t *testing.T) {
	requireLoadError(t, `{"schema_version": 2, "components": {}}`, "schema_version is 2")
	requireLoadError(t, `{"components": {}}`, "schema_version is 0")
}

func TestPromptSetRejectsTemplateMissingContext(t *testing.T) {
	requireLoadError(t, `{"schema_version": 1, "components": {"template_default": "Question: {{question}}\nAnswer:"}}`,
		"template_default must contain {{context}}")
}

func TestPromptSetRejectsTemporalWithoutAnswerMarker(t *testing.T) {
	requireLoadError(t, `{"schema_version": 1, "components": {"template_temporal": "{{context}}\n{{question}}\nThink, then reply."}}`,
		`template_temporal must contain "Answer: "`)
	requireLoadError(t, `{"schema_version": 1, "components": {"template_aggregative": "{{context}}\n{{question}}\nCount them."}}`,
		`template_aggregative must contain "Answer: "`)
}

func TestPromptSetRejectsBenchmarkPreferenceWithoutRubricLead(t *testing.T) {
	requireLoadError(t, `{"schema_version": 1, "components": {"template_preference_benchmark": "{{context}}\n{{question}}\nWhat do they like?"}}`,
		`template_preference_benchmark must contain "The user would prefer"`)
	requireLoadError(t, `{"schema_version": 1, "components": {"template_preference_chat": "{{context}}\n{{question}}\nStart with \"The user would prefer\"."}}`,
		`template_preference_chat must not contain "The user would prefer"`)
}

func TestPromptSetRejectsUnresolvedPlaceholder(t *testing.T) {
	requireLoadError(t, `{"schema_version": 1, "components": {"template_default": "{{context}}\n{{question}}\n{{quesiton}}\nAnswer:"}}`,
		"unresolved placeholder {{quesiton}}")
	// {{today}} is substituted only inside today_line.
	requireLoadError(t, `{"schema_version": 1, "components": {"template_default": "{{today}}\n{{context}}\n{{question}}\nAnswer:"}}`,
		"unresolved placeholder {{today}}")
	// A clause is inserted verbatim, never expanded.
	requireLoadError(t, `{"schema_version": 1, "components": {"irrelevance_clause": "see {{question}}"}}`,
		"unresolved placeholder {{question}}")
}

func TestPromptSetDigestIsCanonical(t *testing.T) {
	a, err := LoadPromptSet([]byte(`{"schema_version": 1, "name": "a", "components": {"concise_clause": "Short.", "today_line": "Date: {{today}}."}}`))
	if err != nil {
		t.Fatal(err)
	}
	b, err := LoadPromptSet([]byte(`{"name": "b", "components": {"today_line": "Date: {{today}}.", "concise_clause": "Short."}, "schema_version": 1}`))
	if err != nil {
		t.Fatal(err)
	}
	if a.Digest() != b.Digest() {
		t.Errorf("key order or name changed the digest: %s vs %s", a.Digest(), b.Digest())
	}
	if len(a.Digest()) != 12 {
		t.Errorf("digest %q is not 12 hex", a.Digest())
	}
	if a.Digest() == DefaultPromptSet().Digest() {
		t.Error("different text produced the default digest")
	}
	// The seed (every key, defaults) and an empty override are the same text.
	empty, err := LoadPromptSet([]byte(`{"schema_version": 1, "components": {}}`))
	if err != nil {
		t.Fatal(err)
	}
	if empty.Digest() != DefaultPromptSet().Digest() {
		t.Error("an empty override must digest like the defaults")
	}
}

func TestSetPromptSetChangesBuildPrompt(t *testing.T) {
	t.Cleanup(func() { SetPromptSet(nil) })
	ps, err := LoadPromptSet([]byte(`{"schema_version": 1, "components": {"template_default": "PLUMBING\n{{context}}\n{{question}}"}}`))
	if err != nil {
		t.Fatal(err)
	}
	SetPromptSet(&ps)
	// The set is copied: mutating the caller's map must not leak in.
	ps.Components["template_default"] = "mutated {{context}} {{question}}"
	if got := BuildPrompt("q?", "ctx", QuestionDefault, "", true); got != "PLUMBING\nctx\nq?" {
		t.Errorf("BuildPrompt did not use the installed set: %q", got)
	}
	if got := ActivePromptSet().Overridden(); !reflect.DeepEqual(got, []string{"template_default"}) {
		t.Errorf("ActivePromptSet().Overridden() = %v", got)
	}
	SetPromptSet(nil)
	if got := BuildPrompt("q?", "ctx", QuestionDefault, "", true); got != legacyBuildPrompt("q?", "ctx", QuestionDefault, "", true) {
		t.Error("SetPromptSet(nil) did not restore the compiled defaults")
	}
}

func TestLoadPromptOverridesFromEnv_UnsetIsNoop(t *testing.T) {
	t.Cleanup(func() { SetPromptSet(nil) })
	t.Setenv(EnvPromptFile, "")
	path, err := LoadPromptOverridesFromEnv()
	if path != "" || err != nil {
		t.Fatalf("unset: got (%q, %v), want (\"\", nil)", path, err)
	}
	if ActivePromptSet().Digest() != DefaultPromptSet().Digest() {
		t.Error("unset variable changed the active set")
	}

	// And a valid file installs.
	file := filepath.Join(t.TempDir(), "p.json")
	if err := os.WriteFile(file, []byte(`{"schema_version": 1, "name": "n", "components": {"concise_clause": "Short."}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvPromptFile, file)
	path, err = LoadPromptOverridesFromEnv()
	if err != nil || path != file {
		t.Fatalf("valid file: got (%q, %v)", path, err)
	}
	if got := ActivePromptSet(); got.Name != "n" || got.Components["concise_clause"] != "Short." {
		t.Errorf("valid file not installed: %+v", got.Name)
	}
}

func TestLoadPromptOverridesFromEnv_MalformedFileFails(t *testing.T) {
	t.Cleanup(func() { SetPromptSet(nil) })
	before := ActivePromptSet().Digest()
	dir := t.TempDir()
	for name, body := range map[string]string{
		"syntax.json":     `{"schema_version": 1, "components": {`,
		"no-context.json": `{"schema_version": 1, "components": {"template_default": "{{question}}"}}`,
	} {
		file := filepath.Join(dir, name)
		if err := os.WriteFile(file, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Setenv(EnvPromptFile, file)
		if _, err := LoadPromptOverridesFromEnv(); err == nil || !strings.Contains(err.Error(), EnvPromptFile) {
			t.Errorf("%s: want an error naming %s, got %v", name, EnvPromptFile, err)
		}
		if ActivePromptSet().Digest() != before {
			t.Errorf("%s: a failed load changed the active set", name)
		}
	}
	t.Setenv(EnvPromptFile, filepath.Join(dir, "missing.json"))
	if _, err := LoadPromptOverridesFromEnv(); err == nil {
		t.Error("a missing file must be an error, not a silent fallback")
	}
}

// legacyBuildPrompt is BuildPrompt as it was before prompt text became data,
// copied verbatim. TestBuildPromptBytesPinnedToPreRefactor holds the compiled
// defaults to it.
func legacyBuildPrompt(question, context string, questionType QuestionType, today string, concise bool) string {
	dateLine := "\n"
	if today != "" {
		dateLine = fmt.Sprintf("\nToday's date is %s.\n", today)
	}

	kuLine := ""
	if questionType == QuestionKnowledgeUpdate {
		kuLine = "\nIMPORTANT: If this topic was discussed multiple times, answer based on the MOST RECENT discussion only. Earlier information may be outdated.\n"
	}

	conciseLine := ""
	if concise {
		conciseLine = "\n" + conciseClause + "\n"
	}

	switch questionType {
	case QuestionPreference:
		if !concise {
			// Chat path (shmem ask / ask_memory / dashboard): answer directly.
			// The benchmark rubric format ("The user would prefer... would NOT
			// prefer...") was designed for LongMemEval scoring and looks like
			// prompt exfiltration when surfaced verbatim to end users.
			return fmt.Sprintf(`Answer the question about the user's preferences using their conversation history below.
Be specific: state exactly what the user prefers based on explicit statements or clear evidence in the context.
%s
%s

Context:
%s

Question: %s
Answer:`, dateLine, antiRefusalClause, context, question)
		}
		// Benchmark path: rubric format for LongMemEval scoring.
		return fmt.Sprintf(`You are analyzing a user's conversation history to determine their preferences.
%s
First, identify specific personal details from the conversations relevant to the question:
- Items they own, bought, or mentioned (brands, models, specific things)
- Experiences they had or described
- Preferences they stated or implied
- Context about their situation (job, hobbies, living situation)

Then write a preference statement describing what this user would prefer as a response.
The statement MUST reference the specific details you found — not generic advice.
Start with "The user would prefer" and include what they would AND would not prefer.

%s

Context:
%s

Question: %s

Step 1 - Key personal details:
`, dateLine, antiRefusalClause, context, question)

	case QuestionTemporal:
		return fmt.Sprintf(`Answer the question using the conversation context below.
%s%sThink step by step:
1. Find the relevant events and their EXACT dates/timestamps from the context
2. Calculate precisely (count days/weeks between dates, compare timestamps)
3. Write your final answer on a line starting with "Answer: "

%s

Context:
%s

Question: %s
Reasoning:`, dateLine, kuLine, antiRefusalClause, context, question)

	case QuestionAggregative:
		return fmt.Sprintf(`Answer the question using the conversation context below.
The answer may require combining information from MULTIPLE conversations.
%s
IMPORTANT: Information from DIFFERENT conversations is usually ADDITIVE, not replacing.
If conversation A mentions 3 items and conversation B mentions 2 different items, the total is 5.

Step 1: Systematically go through EACH conversation and list ALL relevant items/instances with specific details.
Step 2: Check for duplicates across conversations — only count unique items.
Step 3: If the question asks "how many", count your listed items carefully. Verify: does your count match the number of items you listed?
Step 4: Write your final answer on a line starting with "Answer: "

%s

Context:
%s

Question: %s

Step 1 - Items from each conversation:
`, dateLine, antiRefusalClause, context, question)

	default:
		// Default and knowledge-update.
		//
		// Earlier versions clamped the model with "Reply with ONLY the
		// answer — no explanation, no preamble." That phrasing was tuned
		// for LongMemEval scoring but produced terse, run-on paragraph
		// answers for `shmem ask` / `ask_memory` / dashboard `/api/ask`.
		// Usability wins for chat (concise=false); benchmark callers pass
		// concise=true to keep the crisp-answer signal and avoid the
		// "Based on the most recent discussion..." preambles ExtractAnswer
		// can't strip.
		// "the retrieved context", not "ONLY the conversation context":
		// what comes back may be ingested records rather than dialogue,
		// and the ONLY framing is what turned an off-topic retrieval into
		// a refusal. See irrelevanceClause.
		return fmt.Sprintf(`Answer the question using the retrieved context below.
Pay attention to dates, timestamps, and session boundaries.
%s
%s
Be SPECIFIC: use exact names, places, dates, and numbers from the context — never give vague answers like "her home country" when a specific name is stated.
%s%s%s
%s

Context:
%s

Question: %s
Answer:`, attributionClause, irrelevanceClause, dateLine, kuLine, conciseLine, antiRefusalClause, context, question)
	}
}
