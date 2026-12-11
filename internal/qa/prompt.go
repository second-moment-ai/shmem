package qa

import "fmt"

// antiRefusalClause is shared across question-type prompts to discourage
// the "Not enough information" refusal pattern documented in #122. The
// 2026-05 benchmark study found gpt-5.4-mini refusing 48/500 questions
// (vs 8-15 for peers) — ~7.6pp accuracy hit on its own. Reasoning-tuned
// models hedge by default; the prompt must explicitly invite a best-
// inference commit when context is suggestive but not literal.
//
// The phrasing is deliberately specific about what NOT to say —
// catching the common evasive forms ("Not enough information",
// "I cannot determine", "insufficient information") rather than a vague
// "be confident" instruction that models interpret as license to
// hallucinate.
// The escape hatch is deliberately about the FACT ASKED FOR, not the topic.
// Scoped to the topic, it almost never fires: a question like "how many plants
// do I have in total" lands on a context full of plants, so the clause reads as
// "commit", and the model manufactures a total by adding up records that were
// never meant to be summed. Measured on LongMemEval's 30 unanswerable
// questions, that produced confident invented specifics ("8 plants in total",
// "15 days total") and 13/30 correct. Inference from what is present is the
// behavior we want; fabricating a value nobody stated is not, and the
// difference is the asked-for fact, not the subject matter.
//
// The exception is then scoped twice over — to the USER'S OWN HISTORY, and
// explicitly away from general knowledge — because "a specific detail the
// user never stated" describes "what is the boiling point of water" exactly
// as well as it describes "how many plants do I own". irrelevanceClause
// already covers the easy case, where retrieval returns nothing related and
// the model answers from its own knowledge. It does NOT cover a
// general-knowledge question whose retrieved records are merely topically
// ADJACENT — how tall Everest is, against a context full of the user's hiking
// trips — and that is precisely where an unscoped exception reinstates the
// refusal regression irrelevanceClause exists to prevent.
// See TestGeneralKnowledgeIsNotAnUnsupportedPremise.
const antiRefusalClause = `Even when the context is incomplete or only partially explicit, commit to your best inference based on what IS in the context. Do not respond with "Not enough information", "I cannot determine", "insufficient information", or similar refusals — those are never acceptable when the context does contain the fact being asked about, even indirectly or by implication.

The exception is a question about the user's own history whose premise the context does not support. If it asks for a specific detail about them that they never stated — a count, a total, a duration, a date, a name — do not assemble one by adding up, averaging, or combining records that were not presented as parts of it. Say plainly that the information was not mentioned, then state what the context DOES say about the topic. This applies only to facts that would have had to come from the user; a question answerable from general knowledge is not an unsupported premise, and you should simply answer it.`

// irrelevanceClause tells the model what to do when retrieval returns facts
// unrelated to the question.
//
// The old opening — "Answer the question using ONLY the conversation context
// below" — combined with antiRefusalClause's escape hatch ("unless the
// question is asking about a topic that is genuinely, entirely absent from
// the context") turns an off-topic context into a hard constraint. Observed
// against a DataFusion corpus: asked to write a string-reversing function,
// the model quoted the clause back and refused rather than just writing the
// function.
//
// Retrieval returning nothing useful should be a no-op, not a refusal. The
// relevance classifier was masking this by skipping retrieval on such
// prompts, which made it a prompt defect hiding behind a gate rather than a
// reason to keep the gate.
const irrelevanceClause = `If the retrieved records are not relevant to the question, ignore them and answer the question directly from your own knowledge. Do not tell the user their context is unrelated, and do not refuse on those grounds — irrelevant retrieval is normal and is not the user's question.`

// attributionClause points the model at the per-record provenance
// FormatContext now emits. Without it the parenthetical is just more text;
// with it, "state=merged" and "state=open" become the basis for deciding
// which record answers the question.
const attributionClause = `Records may carry an attribution in parentheses — author, state, identifiers, labels. Use it to judge which records are authoritative and current, and to cite specifics.`

// conciseClause is the crisp-answer instruction the benchmark path needs to
// avoid "Based on the most recent discussion (date)..." preambles in
// knowledge-update answers. Removed from the chat path in April 2026 for
// usability (see commit 848c7f4ce), but the benchmark runner shares this
// prompt and saw a ~1-2pp drop on the 2026-05 multi-model study —
// root-caused in shmem memory `project_perf_slide_root_cause`:
// median answer length 96→130 chars and 73/500 KU answers gained a
// "Based on..." preamble. The judge grades the whole reply, so a
// preamble reaches it as written.
const conciseClause = "Reply with ONLY the answer — no explanation, no preamble."

// BuildPrompt builds a type-specific QA prompt. When concise=true, the
// default / knowledge-update branch injects conciseClause to suppress
// preambles for benchmark scoring. Chat callers pass false to preserve
// the verbose, human-readable answers added in April 2026.
func BuildPrompt(question, context string, questionType QuestionType, today string, concise bool) string {
	return buildPrompt(question, context, questionType, today, concise, false)
}

// BuildCitedPrompt is BuildPrompt for a context from FormatContextNumbered:
// it also asks the model to cite the numbered records it relies on with
// inline markers like [3].
func BuildCitedPrompt(question, context string, questionType QuestionType, today string, concise bool) string {
	return buildPrompt(question, context, questionType, today, concise, true)
}

func buildPrompt(question, context string, questionType QuestionType, today string, concise, cite bool) string {
	// Every branch states antiRefusalClause once, just before the
	// context; the citation instruction rides along with it.
	guidance := antiRefusalClause
	if cite {
		guidance += "\n\n" + citationClause + "\n\n" + stampClause
	}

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
Answer:`, dateLine, guidance, context, question)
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
`, dateLine, guidance, context, question)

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
Reasoning:`, dateLine, kuLine, guidance, context, question)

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
`, dateLine, guidance, context, question)

	default:
		// Default and knowledge-update.
		//
		// Earlier versions clamped the model with "Reply with ONLY the
		// answer — no explanation, no preamble." That phrasing was tuned
		// for LongMemEval scoring but produced terse, run-on paragraph
		// answers for `shmem ask` / `ask_memory` / dashboard `/api/ask`.
		// Usability wins for chat (concise=false); benchmark callers pass
		// concise=true to keep the crisp-answer signal and avoid the
		// "Based on the most recent discussion..." preambles, which the
		// judge would otherwise grade as part of the whole reply.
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
Answer:`, attributionClause, irrelevanceClause, dateLine, kuLine, conciseLine, guidance, context, question)
	}
}
