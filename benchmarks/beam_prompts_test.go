package benchmarks

// BEAM prompt templates.
//
// The nugget judge prompt and the event-ordering extraction and alignment
// prompts derive from the mem0ai/memory-benchmarks repository
// (https://github.com/mem0ai/memory-benchmarks, Apache License 2.0,
// copyright Mem0 AI), benchmarks/beam/prompts.py, which itself describes
// the judge as a port of BEAM's unified_llm_judge_base_prompt (Tavakoli et
// al., "Beyond a Million Tokens", ICLR 2026, arXiv:2510.27246). They are
// reproduced here so the judge wording is the published one and not ours.
//
// The answer prompt is NOT taken from there: the ask arm uses shmem's own
// production prompt (qa.Pipeline.Ask), and the no-context arm uses the same
// shmem prompt with an empty context, so the two arms differ only in what
// shmem retrieved.

import (
	"fmt"
	"strings"
)

// beamQuestionTypes lists the ten BEAM abilities in the order the dataset
// and the paper use. Every conversation carries two questions per ability.
var beamQuestionTypes = []string{
	"abstention",
	"contradiction_resolution",
	"event_ordering",
	"information_extraction",
	"instruction_following",
	"knowledge_update",
	"multi_session_reasoning",
	"preference_following",
	"summarization",
	"temporal_reasoning",
}

const beamJudgeSystemPrompt = "You are an expert evaluator assessing whether an AI assistant's response satisfies " +
	"specific rubric criteria. You must be objective, fair, and consistent. " +
	"Return ONLY valid JSON with the exact format requested."

// beamNuggetJudgePrompt builds the prompt that scores one rubric nugget
// against one answer on BEAM's 0 / 0.5 / 1 scale.
func beamNuggetJudgePrompt(question, nugget, answer string) string {
	return fmt.Sprintf(`Evaluate whether the following LLM response demonstrates compliance with the specified RUBRIC CRITERION.

QUESTION:
%s

LLM RESPONSE:
%s

RUBRIC CRITERION:
%s

SCORING GUIDELINES:

First, determine whether the rubric criterion is a POSITIVE requirement (the response SHOULD include something) or a NEGATIVE constraint (the response SHOULD NOT include something).

**For POSITIVE requirements** (response should contain, mention, or demonstrate something):
- **1.0 (Complete Compliance)**: The required element is present, accurate, and complete. The response fully and clearly satisfies the rubric criterion.
- **0.5 (Partial Compliance)**: The required element is partially present, has minor inaccuracies, or is incomplete. The core intent is present but not fully realized.
- **0.0 (No Compliance)**: The required element is missing, incorrect, or the response is entirely off-topic / non-responsive.

**For NEGATIVE constraints** (response should NOT contain or should avoid something):
- **1.0 (Complete Compliance)**: The response is responsive to the question AND the prohibited element is absent.
- **0.5 (Partial Compliance)**: The response is responsive but contains a borderline or ambiguous reference to the prohibited element.
- **0.0 (No Compliance)**: The prohibited element is present in the response, OR the response is non-responsive (off-topic, refusal, empty).

**Compound statement handling**: If the rubric criterion contains "and" or commas connecting multiple required elements:
- All elements present and correct = 1.0
- Some (but not all) elements present and correct = 0.5
- No elements present or correct = 0.0

EVALUATION RULES:
1. **Semantic tolerance**: Paraphrases and synonyms are acceptable. The response does not need to use the exact same words as the rubric.
2. **Numeric and date equivalence**: Treat equivalent representations as identical. "$68,000" = "68k" = "sixty-eight thousand dollars". "2 years" = "24 months". Prefer normalized comparison for numbers, currencies, dates, and durations.
3. **Case / punctuation / whitespace tolerance**: Differences in capitalization, punctuation, and whitespace must be ignored when comparing content.
4. **Hedging tolerance**: Do not penalize hedging language ("I think", "probably", "it seems"), passive voice, or verbosity if the substantive content satisfies the rubric criterion.
5. **Style neutrality**: Do not penalize for tone, formatting, or length unless the rubric criterion specifically requires a particular format.
6. **Responsiveness**: If the LLM response is completely off-topic or refuses to answer, score 0.0 for all criteria.
7. **Independence**: Evaluate this criterion in isolation — do not consider other rubric items.
8. **Specificity matters**: Vague or generic answers that could apply to any question score lower than specific, detailed answers.

STEP-BY-STEP EVALUATION:
Follow these steps in order:
1. **Understand the Requirement**: Read the rubric criterion and classify it as a positive requirement or a negative constraint.
2. **Parse Compound Statements**: If the criterion contains multiple sub-requirements joined by "and" or commas, identify each element separately.
3. **Check Compliance**: Compare the LLM response against each element, applying the tolerance rules above (semantic, numeric, case, hedging).
4. **Assign Score**: Use the appropriate scoring table (positive or negative) and compound-statement rule to determine the score.
5. **Provide Reasoning**: Write a concise explanation referencing which elements were or were not satisfied.

Return your evaluation as a JSON object with exactly two fields:
{"score": <0.0 or 0.5 or 1.0>, "reason": "<one concise sentence explaining your score>"}`, question, answer, nugget)
}

// beamEventExtractionPrompt asks for the events an answer names, in the
// order the answer presents them. The first half of BEAM's event-ordering
// metric: the second half aligns each event to the rubric.
func beamEventExtractionPrompt(answer string) string {
	return fmt.Sprintf(`Extract all distinct events or facts mentioned in the following response,
in the exact order they are presented. Return ONLY a JSON array of short event descriptions.

RESPONSE:
%s

Return format: ["event 1 description", "event 2 description", ...]`, answer)
}

// beamEventAlignmentPrompt maps one extracted event onto the rubric's
// reference events, or -1 when it matches none. BEAM calls this step the
// equivalence detector; it is what lets wording differ without counting as
// an ordering error.
func beamEventAlignmentPrompt(extracted string, rubricEvents []string) string {
	var b strings.Builder
	for i, e := range rubricEvents {
		fmt.Fprintf(&b, "%d. %s\n", i, e)
	}
	return fmt.Sprintf(`Given the following extracted event from an LLM response, determine which
reference event it best corresponds to. Return ONLY a JSON object.

EXTRACTED EVENT:
%s

REFERENCE EVENTS:
%s
If the extracted event matches one of the reference events (even approximately or paraphrased),
return the 0-based index. If it doesn't match any, return -1.

Return format: {"index": <integer>, "reason": "<brief explanation>"}`, extracted, b.String())
}
