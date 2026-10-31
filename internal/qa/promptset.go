package qa

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/second-moment-ai/shmem/internal/config"
)

// A PromptSet is the text BuildPrompt assembles a QA prompt from: the shared
// clauses, the conditional lines, and one template per question shape.
//
// It exists as a measurement seam, like SHMEM_QA_MAX_FACTS: setting
// SHMEM_QA_PROMPT_FILE to a JSON file lets a benchmark run (or an operator)
// try different prompt text from the outside without recompiling. The
// compiled defaults are the constants and templates in prompt.go; a file
// overrides any subset of them. `shmem config prompts` prints the effective
// set in the file format, so the defaults are also the seed for a new file.
//
// File format:
//
//	{"schema_version": 1, "name": "...", "components": {"<key>": "<text>", ...}}
//
// Templates use {{placeholders}} ({{question}}, {{context}}, {{today_line}},
// {{knowledge_update_line}}, {{concise_line}} and one per clause), substituted
// in a single pass, so text inside a substituted value is never expanded.
type PromptSet struct {
	SchemaVersion int               `json:"schema_version"`
	Name          string            `json:"name,omitempty"`
	Components    map[string]string `json:"components"`
}

// PromptSetSchemaVersion is the only schema_version LoadPromptSet accepts.
const PromptSetSchemaVersion = 1

// EnvPromptFile names the prompt file that overrides the compiled defaults.
const EnvPromptFile = "SHMEM_QA_PROMPT_FILE"

// Component keys.
const (
	keyAntiRefusal                 = "anti_refusal_clause"
	keyIrrelevance                 = "irrelevance_clause"
	keyAttribution                 = "attribution_clause"
	keyConcise                     = "concise_clause"
	keyKnowledgeUpdate             = "knowledge_update_line"
	keyTodayLine                   = "today_line"
	keyTemplatePreferenceChat      = "template_preference_chat"
	keyTemplatePreferenceBenchmark = "template_preference_benchmark"
	keyTemplateTemporal            = "template_temporal"
	keyTemplateAggregative         = "template_aggregative"
	keyTemplateDefault             = "template_default"
	placeholderPrefix              = "{{"
	preferenceRubricLead           = "The user would prefer"
	answerMarker                   = "Answer: "
	placeholderToday               = "{{today}}"
	placeholderQuestion            = "{{question}}"
	placeholderContext             = "{{context}}"
	placeholderTodayLine           = "{{today_line}}"
	placeholderKnowledgeUpdateLine = "{{knowledge_update_line}}"
	placeholderConciseLine         = "{{concise_line}}"
	placeholderAntiRefusal         = "{{anti_refusal_clause}}"
	placeholderIrrelevance         = "{{irrelevance_clause}}"
	placeholderAttribution         = "{{attribution_clause}}"
)

// knowledgeUpdateLine asks a knowledge-update question to prefer the latest
// statement over earlier ones.
const knowledgeUpdateLine = "IMPORTANT: If this topic was discussed multiple times, answer based on the MOST RECENT discussion only. Earlier information may be outdated."

// todayLine gives the model the question's date; {{today}} is the date.
const todayLine = "Today's date is {{today}}."

// templatePreferenceChat is the chat path (shmem ask / ask_memory /
// dashboard): answer directly. The benchmark rubric format ("The user would
// prefer... would NOT prefer...") was designed for LongMemEval scoring and
// looks like prompt exfiltration when surfaced verbatim to end users.
const templatePreferenceChat = `Answer the question about the user's preferences using their conversation history below.
Be specific: state exactly what the user prefers based on explicit statements or clear evidence in the context.
{{today_line}}
{{anti_refusal_clause}}

Context:
{{context}}

Question: {{question}}
Answer:`

// templatePreferenceBenchmark is the benchmark path: rubric format for
// LongMemEval scoring. ExtractAnswer keys on "The user would prefer".
const templatePreferenceBenchmark = `You are analyzing a user's conversation history to determine their preferences.
{{today_line}}
First, identify specific personal details from the conversations relevant to the question:
- Items they own, bought, or mentioned (brands, models, specific things)
- Experiences they had or described
- Preferences they stated or implied
- Context about their situation (job, hobbies, living situation)

Then write a preference statement describing what this user would prefer as a response.
The statement MUST reference the specific details you found — not generic advice.
Start with "The user would prefer" and include what they would AND would not prefer.

{{anti_refusal_clause}}

Context:
{{context}}

Question: {{question}}

Step 1 - Key personal details:
`

// templateTemporal reasons step by step; ExtractAnswer keys on "Answer: ".
const templateTemporal = `Answer the question using the conversation context below.
{{today_line}}{{knowledge_update_line}}Think step by step:
1. Find the relevant events and their EXACT dates/timestamps from the context
2. Calculate precisely (count days/weeks between dates, compare timestamps)
3. Write your final answer on a line starting with "Answer: "

{{anti_refusal_clause}}

Context:
{{context}}

Question: {{question}}
Reasoning:`

// templateAggregative lists then counts; ExtractAnswer keys on "Answer: ".
const templateAggregative = `Answer the question using the conversation context below.
The answer may require combining information from MULTIPLE conversations.
{{today_line}}
IMPORTANT: Information from DIFFERENT conversations is usually ADDITIVE, not replacing.
If conversation A mentions 3 items and conversation B mentions 2 different items, the total is 5.

Step 1: Systematically go through EACH conversation and list ALL relevant items/instances with specific details.
Step 2: Check for duplicates across conversations — only count unique items.
Step 3: If the question asks "how many", count your listed items carefully. Verify: does your count match the number of items you listed?
Step 4: Write your final answer on a line starting with "Answer: "

{{anti_refusal_clause}}

Context:
{{context}}

Question: {{question}}

Step 1 - Items from each conversation:
`

// templateDefault serves the default, knowledge-update and self shapes.
//
// Earlier versions clamped the model with "Reply with ONLY the answer — no
// explanation, no preamble." That phrasing was tuned for LongMemEval scoring
// but produced terse, run-on paragraph answers for `shmem ask` /
// `ask_memory` / dashboard `/api/ask`. Usability wins for chat
// (concise=false); benchmark callers pass concise=true to keep the
// crisp-answer signal ({{concise_line}}) and avoid the "Based on the most
// recent discussion..." preambles ExtractAnswer can't strip.
//
// "the retrieved context", not "ONLY the conversation context": what comes
// back may be ingested records rather than dialogue, and the ONLY framing is
// what turned an off-topic retrieval into a refusal. See irrelevanceClause.
const templateDefault = `Answer the question using the retrieved context below.
Pay attention to dates, timestamps, and session boundaries.
{{attribution_clause}}
{{irrelevance_clause}}
Be SPECIFIC: use exact names, places, dates, and numbers from the context — never give vague answers like "her home country" when a specific name is stated.
{{today_line}}{{knowledge_update_line}}{{concise_line}}
{{anti_refusal_clause}}

Context:
{{context}}

Question: {{question}}
Answer:`

// defaultComponents is every component's compiled value. Every key a file
// may set appears here, so it is also the list of known keys.
var defaultComponents = map[string]string{
	keyAntiRefusal:                 antiRefusalClause,
	keyIrrelevance:                 irrelevanceClause,
	keyAttribution:                 attributionClause,
	keyConcise:                     conciseClause,
	keyKnowledgeUpdate:             knowledgeUpdateLine,
	keyTodayLine:                   todayLine,
	keyTemplatePreferenceChat:      templatePreferenceChat,
	keyTemplatePreferenceBenchmark: templatePreferenceBenchmark,
	keyTemplateTemporal:            templateTemporal,
	keyTemplateAggregative:         templateAggregative,
	keyTemplateDefault:             templateDefault,
}

// DefaultPromptSet returns the compiled defaults, every key present.
func DefaultPromptSet() PromptSet {
	return PromptSet{SchemaVersion: PromptSetSchemaVersion, Components: cloneComponents(defaultComponents)}
}

// PromptComponentKeys returns every component key, sorted.
func PromptComponentKeys() []string {
	keys := make([]string, 0, len(defaultComponents))
	for k := range defaultComponents {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// LoadPromptSet parses a prompt file, fills the keys it leaves out from the
// compiled defaults, and validates the result. A file that fails any check is
// an error; there is no partial or silent fallback.
func LoadPromptSet(data []byte) (PromptSet, error) {
	var file PromptSet
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return PromptSet{}, fmt.Errorf("parse prompt set: %w", err)
	}
	if dec.More() {
		return PromptSet{}, fmt.Errorf("parse prompt set: trailing data after the JSON object")
	}
	if file.SchemaVersion != PromptSetSchemaVersion {
		return PromptSet{}, fmt.Errorf("prompt set schema_version is %d; want %d", file.SchemaVersion, PromptSetSchemaVersion)
	}
	ps := DefaultPromptSet()
	ps.Name = file.Name
	for k, v := range file.Components {
		ps.Components[k] = v
	}
	if err := ps.Validate(); err != nil {
		return PromptSet{}, err
	}
	return ps, nil
}

// LoadPromptSetFile is LoadPromptSet over a file's contents.
func LoadPromptSetFile(path string) (PromptSet, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return PromptSet{}, err
	}
	ps, err := LoadPromptSet(data)
	if err != nil {
		return PromptSet{}, fmt.Errorf("%s: %w", path, err)
	}
	return ps, nil
}

// Validate checks what the rest of the pipeline depends on, not what makes a
// prompt good: the keys are known, every template carries the question and
// the context, the answer extractor's markers are where ExtractAnswer looks
// for them, and no placeholder is left unresolved. Whether a prompt keeps the
// behaviors the prompt tests guard (best-inference commitment, no invented
// totals) is a question for a measurement, so it is deliberately not checked
// here.
func (ps PromptSet) Validate() error {
	if ps.SchemaVersion != PromptSetSchemaVersion {
		return fmt.Errorf("prompt set schema_version is %d; want %d", ps.SchemaVersion, PromptSetSchemaVersion)
	}
	var problems []string
	for _, k := range sortedKeys(ps.Components) {
		if _, ok := defaultComponents[k]; !ok {
			problems = append(problems, fmt.Sprintf("unknown component %q (known: %s)", k, strings.Join(PromptComponentKeys(), ", ")))
		}
	}
	for _, k := range PromptComponentKeys() {
		if _, ok := ps.Components[k]; !ok {
			problems = append(problems, fmt.Sprintf("component %q is missing", k))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid prompt set: %s", strings.Join(problems, "; "))
	}

	for _, k := range []string{keyTemplatePreferenceChat, keyTemplatePreferenceBenchmark, keyTemplateTemporal, keyTemplateAggregative, keyTemplateDefault} {
		for _, ph := range []string{placeholderQuestion, placeholderContext} {
			if !strings.Contains(ps.Components[k], ph) {
				problems = append(problems, fmt.Sprintf("%s must contain %s", k, ph))
			}
		}
	}
	// ExtractAnswer reads the line after "Answer: " for these two shapes.
	for _, k := range []string{keyTemplateTemporal, keyTemplateAggregative} {
		if !strings.Contains(ps.Components[k], answerMarker) {
			problems = append(problems, fmt.Sprintf("%s must contain %q: ExtractAnswer looks for that marker", k, answerMarker))
		}
	}
	// ExtractAnswer keys the benchmark preference answer on the rubric lead,
	// and the chat path must not show end users the rubric.
	if !strings.Contains(ps.Components[keyTemplatePreferenceBenchmark], preferenceRubricLead) {
		problems = append(problems, fmt.Sprintf("%s must contain %q: ExtractAnswer looks for it", keyTemplatePreferenceBenchmark, preferenceRubricLead))
	}
	if strings.Contains(ps.Components[keyTemplatePreferenceChat], preferenceRubricLead) {
		problems = append(problems, fmt.Sprintf("%s must not contain %q: that is the benchmark rubric, not a chat answer", keyTemplatePreferenceChat, preferenceRubricLead))
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid prompt set: %s", strings.Join(problems, "; "))
	}

	// Render every shape with sentinel values: a placeholder left behind is a
	// typo ({{quesiton}}) or one used where it is not substituted.
	seen := map[string]bool{}
	for _, qt := range allQuestionTypes {
		for _, concise := range []bool{false, true} {
			for _, today := range []string{"", "2000/01/01"} {
				out := ps.Build("SENTINEL-QUESTION", "SENTINEL-CONTEXT", qt, today, concise)
				if i := strings.Index(out, placeholderPrefix); i >= 0 {
					end := strings.Index(out[i:], "}}")
					frag := out[i:]
					if end >= 0 {
						frag = out[i : i+end+2]
					} else if len(frag) > 30 {
						frag = frag[:30]
					}
					if !seen[frag] {
						seen[frag] = true
						problems = append(problems, fmt.Sprintf("unresolved placeholder %s in the %s prompt", frag, qt))
					}
				}
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("invalid prompt set: %s", strings.Join(problems, "; "))
	}
	return nil
}

// allQuestionTypes is every QuestionType Build distinguishes.
var allQuestionTypes = []QuestionType{
	QuestionTemporal, QuestionAggregative, QuestionKnowledgeUpdate,
	QuestionPreference, QuestionSelf, QuestionDefault,
}

// Digest identifies the prompt text: sha256 over the canonical JSON of the
// schema version and the full component map (sorted keys; the name is left
// out, so renaming a file does not change it), first 12 hex. A partial file
// and the full file it expands to have the same digest.
func (ps PromptSet) Digest() string {
	canonical := struct {
		SchemaVersion int               `json:"schema_version"`
		Components    map[string]string `json:"components"`
	}{ps.SchemaVersion, ps.Components}
	data, err := json.Marshal(canonical) // map keys are sorted by encoding/json
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])[:12]
}

// Overridden returns the keys whose text differs from the compiled defaults,
// sorted; never nil.
func (ps PromptSet) Overridden() []string {
	out := []string{}
	for _, k := range sortedKeys(ps.Components) {
		if def, ok := defaultComponents[k]; !ok || def != ps.Components[k] {
			out = append(out, k)
		}
	}
	return out
}

// Build assembles the prompt for one question. The three conditional slots
// keep the glue the prompt has always had, so the compiled defaults render
// byte-for-byte what BuildPrompt rendered before prompts became data:
// {{today_line}} is a bare newline without a date; {{knowledge_update_line}}
// and {{concise_line}} are empty unless they apply.
func (ps PromptSet) Build(question, context string, questionType QuestionType, today string, concise bool) string {
	c := ps.Components

	todaySlot := "\n"
	if today != "" {
		todaySlot = "\n" + strings.ReplaceAll(c[keyTodayLine], placeholderToday, today) + "\n"
	}
	kuSlot := ""
	if questionType == QuestionKnowledgeUpdate {
		kuSlot = "\n" + c[keyKnowledgeUpdate] + "\n"
	}
	conciseSlot := ""
	if concise {
		conciseSlot = "\n" + c[keyConcise] + "\n"
	}

	var template string
	switch questionType {
	case QuestionPreference:
		if concise {
			template = c[keyTemplatePreferenceBenchmark]
		} else {
			template = c[keyTemplatePreferenceChat]
		}
	case QuestionTemporal:
		template = c[keyTemplateTemporal]
	case QuestionAggregative:
		template = c[keyTemplateAggregative]
	default:
		template = c[keyTemplateDefault]
	}

	return strings.NewReplacer(
		placeholderQuestion, question,
		placeholderContext, context,
		placeholderTodayLine, todaySlot,
		placeholderKnowledgeUpdateLine, kuSlot,
		placeholderConciseLine, conciseSlot,
		placeholderAntiRefusal, c[keyAntiRefusal],
		placeholderIrrelevance, c[keyIrrelevance],
		placeholderAttribution, c[keyAttribution],
	).Replace(template)
}

// active is the process-wide prompt set; nil means the compiled defaults.
var active atomic.Pointer[PromptSet]

// defaultSet backs BuildPrompt when no override is set. Build only reads it.
var defaultSet = DefaultPromptSet()

// SetPromptSet replaces the process-wide prompt set; nil restores the
// compiled defaults. The set is copied, so later changes to ps do not leak in.
func SetPromptSet(ps *PromptSet) {
	if ps == nil {
		active.Store(nil)
		return
	}
	cp := PromptSet{SchemaVersion: ps.SchemaVersion, Name: ps.Name, Components: cloneComponents(ps.Components)}
	active.Store(&cp)
}

// ActivePromptSet returns a copy of the prompt set BuildPrompt uses.
func ActivePromptSet() PromptSet {
	ps := activeSet()
	return PromptSet{SchemaVersion: ps.SchemaVersion, Name: ps.Name, Components: cloneComponents(ps.Components)}
}

func activeSet() *PromptSet {
	if ps := active.Load(); ps != nil {
		return ps
	}
	return &defaultSet
}

// LoadPromptOverridesFromEnv installs the prompt set named by
// SHMEM_QA_PROMPT_FILE. Unset is a no-op: ("", nil), active set unchanged. A
// file that cannot be read or fails validation is an error and leaves the
// active set unchanged; the caller should fail rather than run on defaults the
// operator did not ask for.
func LoadPromptOverridesFromEnv() (string, error) {
	path := os.Getenv(EnvPromptFile)
	if path == "" {
		return "", nil
	}
	// Read once and kept for the life of the process, so register the file
	// for the stdio server's change detection (config.RecordRead).
	config.RecordRead(path)
	ps, err := LoadPromptSetFile(path)
	if err != nil {
		return path, fmt.Errorf("%s: %w", EnvPromptFile, err)
	}
	SetPromptSet(&ps)
	return path, nil
}

func cloneComponents(in map[string]string) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
