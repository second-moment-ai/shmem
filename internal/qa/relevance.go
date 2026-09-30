package qa

import (
	"os"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Read-time, query-aware relevance down-weighting.
//
// A fact is classified into a "signal class", and — for a given question type
// — that class maps to a score multiplier passed into db.Recall as its
// Downweight function. Recall applies it before top-N truncation, so
// low-signal facts fall below substantive ones for THAT query. Nothing is
// dropped from storage; this only shapes ranking per query. It's the read-time
// home of the relevance judgment that must NOT live at ingest (capture stays
// faithful) — see the capture-all principle.
//
// The class signatures here are the same ones that would otherwise have been
// ingest-drop rules (tool captures, self-answer echoes, harness boilerplate),
// repurposed as weighting features. The weights are hand-set.
//
// How this was validated, and why not by benchmark: LongMemEval cannot see
// this layer. Its corpus is clean — no tool captures, no self-answer echoes —
// so every fact classifies as substantive and every multiplier is 1.0. A
// sweep there would report no difference, and reading that as "the layer does
// not matter" would be wrong. What it was validated against is a real
// 24k-fact dogfood corpus, where tool captures were crowding substantive
// statements out of the top-8 for an "engineering principles" query and this
// layer recovered them.
//
// So the weights stay hand-set until there is enough real usage on noisy
// corpora to recalibrate from. SHMEM_QA_DOWNWEIGHT=off is the kill switch in
// the meantime. An earlier version of this comment promised an
// offline-judge / LongMemEval sweep; that plan was superseded two days later
// by the finding above and never should have outlived it.

type factSignal int

const (
	signalSubstantive factSignal = iota // genuine user / assistant statements
	signalToolCapture                   // [Bash]/[Read]/… tool-output captures
	signalSelfAnswer                    // captured shmem answers or ask/query echoes
	signalBoilerplate                   // harness machinery (compaction summaries, notifications, skill loads)
)

var toolPrefixes = []string{
	"[Bash]", "[Read]", "[Edit]", "[Write]", "[Grep]",
	"[Glob]", "[Agent]", "[WebSearch]", "[WebFetch]",
}

// classifyFactSignal buckets a fact by how much genuine memory signal it
// carries for synthesis, using cheap content/source heuristics.
func classifyFactSignal(f types.Fact) factSignal {
	c := f.Content
	// Harness machinery captured verbatim — never memory the user meant to keep.
	if strings.Contains(c, "This session is being continued from a previous conversation") ||
		strings.Contains(c, "<task-notification>") ||
		strings.Contains(c, "<system-reminder>") ||
		strings.Contains(c, "Base directory for this skill:") {
		return signalBoilerplate
	}
	// A captured shmem answer or ask/query invocation echoing back — the cause
	// of "it's looking it up in history instead of synthesizing".
	lc := strings.ToLower(c)
	if strings.HasPrefix(c, "[Bash] shmem ask") ||
		strings.HasPrefix(c, "[Bash] shmem query") ||
		strings.Contains(lc, "/api/ask") ||
		strings.Contains(lc, "based on our conversation history") ||
		strings.Contains(lc, "based on the conversation context") {
		return signalSelfAnswer
	}
	// Tool-output capture — by source, or by the hook's formatted prefix.
	if f.Source == types.SourceTool {
		return signalToolCapture
	}
	for _, p := range toolPrefixes {
		if strings.HasPrefix(c, p) {
			return signalToolCapture
		}
	}
	return signalSubstantive
}

// downweightEnabled is the kill switch: SHMEM_QA_DOWNWEIGHT=off (or 0/false/no)
// disables the read-time relevance layer, restoring plain retrieval.
func downweightEnabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SHMEM_QA_DOWNWEIGHT"))) {
	case "off", "0", "false", "no":
		return false
	}
	return true
}

// buildDownweight returns the read-time relevance multiplier for a question
// type, or nil to disable down-weighting entirely (kill switch). Passed to
// db.Recall via RecallOptions.Downweight.
//
// Weights (provisional, pending empirical recalibration):
//   - self-answer echoes & harness boilerplate: 0.1 always — they're pollution
//     regardless of the question, and self-answers cause regurgitation.
//   - tool captures: 0.25 for synthesis-leaning question types (aggregative /
//     preference / self / default), 1.0 otherwise — a temporal or knowledge-update
//     question may legitimately want recent tool activity.
//   - substantive statements: 1.0.
func buildDownweight(qt QuestionType) func(types.Fact) float64 {
	if !downweightEnabled() {
		return nil
	}
	demoteTools := qt == QuestionAggregative || qt == QuestionPreference || qt == QuestionSelf || qt == QuestionDefault
	return func(f types.Fact) float64 {
		switch classifyFactSignal(f) {
		case signalSelfAnswer, signalBoilerplate:
			return 0.1
		case signalToolCapture:
			if demoteTools {
				return 0.25
			}
			return 1.0
		default:
			return 1.0
		}
	}
}
