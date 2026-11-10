package staging

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// evaluatePromptTemplate frames nomination. The evaluator proposes; the
// human (or an explicit share rule) disposes — precision over recall,
// an over-eager scanner trains users to bulk-discard.
const evaluatePromptTemplate = `You review an agent-work activity log and nominate moments worth sharing with the user's team.

Nominate a moment ONLY if it clearly matches one of these rules:
%s%s%s
Requirements:
- Be selective: at most 3 moments, and 0 is a normal answer. Nominate only clearly-complete, clearly-valuable moments — not routine activity, not work still in progress.
- A moment may match several rules. Name the single most specific one — except when it matches rules aimed at different targets (marked "(target: …)"): then emit one nomination per such target, with the same fact indices, each naming its own rule.
- Do NOT re-nominate anything in the "already captured" list for the same target unless the log contains meaningfully NEW information about it. Something captured for one target may still be nominated under a rule aimed at another.
- For each nomination, list the fact indices (the [N] markers below) that constitute the moment: the outcome plus the decisions/failures that led to it.
- Set "distill": false when the facts are clean, self-contained, and readable as-is — they will be shared VERBATIM. Set "distill": true when the span is long, messy (tool noise, fragments), or when sharing it verbatim would violate a NEVER rule — a cleaned summary will be generated instead.
- If a moment matches a NEVER rule and cannot be usefully shared even as a cleaned summary, do not nominate it at all.
- The summary is one sentence a busy teammate reads to decide interest.
- "rule" must be the exact rule title that matched.

Respond with ONLY a JSON array (no prose, no code fences):
[{"title": "<headline, under 10 words>", "summary": "<one sentence>", "rule": "<matching rule title>", "fact_indices": [3, 5, 8], "distill": false}]

Respond with [] if nothing qualifies.

ACTIVITY LOG:
%s`

// Nomination is the evaluator's raw output before storage.
type Nomination struct {
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Rule        string `json:"rule"` // rule title
	FactIndices []int  `json:"fact_indices"`
	// Distill true = the span must be summarized before sharing (messy,
	// or contains never-rule content the summary must omit).
	Distill bool `json:"distill"`
	// Resolved by Evaluate from FactIndices:
	SourceIDs []string `json:"-"`
	Project   string   `json:"-"`
	// CrossProject is set when the cited facts belong to more than one
	// project. Such a span has no single project to route by, so the scan
	// must never auto-share it under one project's share-mode rule — it
	// falls back to a draft for review (see Scan).
	CrossProject bool `json:"-"`
}

// Evaluate asks the LLM which moments in facts (chronological) deserve
// nomination under the given rules, respecting the never rules
// (skip, or mark for a laundering distillation). coverage lists
// headlines already nominated or shared — the evaluator must not
// re-nominate them without new information.
func Evaluate(l llm.LLM, facts []types.Fact, rules, never []Rule, coverage []string) ([]Nomination, error) {
	if len(facts) == 0 {
		return nil, nil
	}
	if !l.CanGenerate() {
		return nil, fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
	}

	ruleBlock := ""
	for _, r := range rules {
		aim := ""
		if r.Target != "" {
			aim = " (target: " + r.Target + ")"
		}
		ruleBlock += fmt.Sprintf("- %s: %s%s\n", r.Title, r.Criteria, aim)
	}
	neverBlock := ""
	if len(never) > 0 {
		neverBlock = "\nNEVER share (skip the moment, or set distill=true so the summary omits this content):\n"
		for _, r := range never {
			neverBlock += fmt.Sprintf("- %s: %s\n", r.Title, r.Criteria)
		}
	}
	coverageBlock := ""
	if len(coverage) > 0 {
		coverageBlock = "\nAlready captured (skip unless meaningfully NEW information appears in the log):\n"
		for _, t := range coverage {
			coverageBlock += "- " + t + "\n"
		}
	}

	out, err := l.Generate(fmt.Sprintf(evaluatePromptTemplate, ruleBlock, neverBlock, coverageBlock, formatNumberedFacts(facts)))
	if err != nil {
		return nil, fmt.Errorf("scan evaluate: %w", err)
	}
	noms, err := parseNominations(out)
	if err != nil {
		return nil, fmt.Errorf("scan evaluate: unparseable model output: %w", err)
	}

	var valid []Nomination
	for _, n := range noms {
		// Collect the cited facts' projects. Deriving n.Project from the
		// first index alone lets a span whose facts mostly belong to a
		// stricter (draft-only) project inherit a laxer project's tag by
		// index order, and that tag then drives auto-share routing — a
		// policy bypass. So set Project only when the span is unambiguous;
		// a mixed span is flagged CrossProject and never auto-shared.
		projectsSeen := map[string]bool{}
		for _, idx := range n.FactIndices {
			if idx >= 0 && idx < len(facts) {
				n.SourceIDs = append(n.SourceIDs, string(facts[idx].ID))
				if p := facts[idx].Project; p != "" {
					projectsSeen[p] = true
				}
			}
		}
		if len(n.SourceIDs) == 0 || n.Title == "" {
			continue // hallucinated indices or empty nomination: drop
		}
		switch len(projectsSeen) {
		case 0:
			n.Project = ""
		case 1:
			for p := range projectsSeen {
				n.Project = p
			}
		default:
			n.Project = ""
			n.CrossProject = true
		}
		valid = append(valid, n)
	}
	return valid, nil
}

// formatNumberedFacts renders facts with [N] index markers the model
// cites back. Reuses the distillation clipping budgets.
func formatNumberedFacts(facts []types.Fact) string {
	var b strings.Builder
	for i, f := range facts {
		single := distill.FormatFactsForDistill([]types.Fact{f})
		fmt.Fprintf(&b, "[%d] %s", i, single)
		if b.Len() > 120000 {
			b.WriteString("…[budget reached]\n")
			break
		}
	}
	return b.String()
}

// parseNominations tolerantly extracts the JSON array from model output
// (some models wrap JSON in fences or prose despite instructions).
func parseNominations(out string) ([]Nomination, error) {
	// Prose around the answer may cite facts as [N] or echo "[]", so
	// slicing from the first "[" to the last "]" doesn't find it. Decode
	// one JSON value from each "[" in turn: a non-empty array of
	// nominations is the answer. An answer-shaped array ("[{") that
	// doesn't decode fails the scan, so it is retried rather than its
	// facts skipped, even if an empty array appears elsewhere; a "[]"
	// counts only when nothing else could be the answer.
	var answerErr error
	empty := false
	for i := strings.Index(out, "["); i >= 0; {
		var noms []Nomination
		err := json.NewDecoder(strings.NewReader(out[i:])).Decode(&noms)
		switch {
		case err == nil && len(noms) > 0:
			return noms, nil
		case err == nil:
			empty = true
		case answerErr == nil && strings.HasPrefix(strings.TrimLeft(out[i+1:], " \t\r\n"), "{"):
			answerErr = err
		}
		next := strings.Index(out[i+1:], "[")
		if next < 0 {
			break
		}
		i += next + 1
	}
	switch {
	case answerErr != nil:
		return nil, answerErr
	case empty:
		return nil, nil
	}
	return nil, fmt.Errorf("no JSON array found")
}
