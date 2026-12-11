package staging

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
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
- For each nomination, list the fact indices (the [N] markers below) that constitute the moment: the person's message that asked for the work, when the log holds it, then the outcome plus the decisions/failures that led to it. That message ships with the moment, so judge it against the NEVER rules like every other fact: it decides "form", and anything in it that can't go belongs in "redact".
- "form" says how the moment is shared, preferring the first that works:
  - "raw": the facts are shared VERBATIM. Use this whenever nothing in them breaks a NEVER rule, even if they are long or include tool output.
  - "redact": some parts can't go, but the rest can. The facts are shared as one new note with just those parts replaced: a name or figure by a placeholder like [client], [amount], [person]; a whole sentence or paragraph that holds NEVER content by [omitted]. Everything else ships as written: explanations, root causes, decisions and proposed fixes are what make a moment worth sharing, so hide one only when a NEVER rule names it. Prefer this over "narrate" whenever a span mixes shareable content with NEVER content in separate sentences or paragraphs. List what to hide in "redact", as narrowly as you can name it, e.g. ["the client's name", "the API key in the config line"].
  - "narrate": the NEVER content is woven through nearly every sentence, so too little would be left after redacting. A new step-by-step record of what happened is written instead, leaving the NEVER content out.
- When you emit one nomination per target for the same facts, don't use "form" or "redact" to separate what each target gets: each target is sent only the parts its rule covers. Use them for NEVER content only.
- If a moment matches a NEVER rule and cannot be usefully shared even as a narrated record, do not nominate it at all.
- The summary is one sentence a busy teammate reads to decide interest.
- "rule" is the matched rule's title alone, exactly as quoted in the rules list above: never its criteria or target.

Respond with ONLY a JSON array (no prose, no code fences):
[{"title": "<headline, under 10 words>", "summary": "<one sentence>", "rule": "<matching rule title>", "fact_indices": [3, 5, 8], "form": "raw", "redact": []}]

Respond with [] if nothing qualifies.

ACTIVITY LOG:
%s`

// The forms a nomination ships in, in order of preference.
const (
	FormRaw     = "raw"
	FormRedact  = "redact"
	FormNarrate = "narrate"
)

// Nomination is the evaluator's raw output before storage.
type Nomination struct {
	Title       string `json:"title"`
	Summary     string `json:"summary"`
	Rule        string `json:"rule"` // rule title
	FactIndices []int  `json:"fact_indices"`
	// Form is how the moment ships: FormRaw (the span itself),
	// FormRedact (the span as one new fact, with what can't go replaced
	// by placeholders), or FormNarrate (one new fact telling what
	// happened). Normalized by parseNominations; never empty after it.
	Form string `json:"form"`
	// Redact names what a FormRedact nomination must hide.
	Redact hideList `json:"redact,omitempty"`
	// LegacyDistill is the boolean an evaluator answering in the older
	// shape sends instead of Form: true means FormNarrate.
	LegacyDistill bool `json:"distill"`
	// omit is what a narration for this nomination must also leave out:
	// the parts of a moment nominated for several targets that only
	// concern the others. Set by the scan, never by the evaluator.
	omit []string
	// unmatched is set when the evaluator's rule is no rule's title,
	// an empty or missing one included; Rule is then empty and named
	// is what it answered. Set by ruleless.
	unmatched bool
	named     string
	// Resolved by Evaluate from FactIndices:
	SourceIDs []string `json:"-"`
	Project   string   `json:"-"`
	// CrossProject is set when the cited facts belong to more than one
	// project. Such a span has no single project to route by, so the scan
	// must never auto-share it under one project's share-mode rule — it
	// falls back to a draft for review (see Scan).
	CrossProject bool `json:"-"`
}

// ErrUnreadable is an evaluation whose answer could not be read, even
// on retry.
var ErrUnreadable = errors.New("scan evaluate: unparseable model output")

// Evaluate asks the LLM which moments in facts (chronological) deserve
// nomination under the given rules, respecting the never rules
// (skip, or mark for redaction or a narrated record). coverage lists
// headlines already nominated or shared — the evaluator must not
// re-nominate them without new information. An answer that can't be
// read is asked for once more; a second miss is ErrUnreadable.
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
		ruleBlock += fmt.Sprintf("- %q: %s%s\n", r.Title, r.Criteria, aim)
	}
	neverBlock := ""
	if len(never) > 0 {
		neverBlock = "\nNEVER share (skip the moment, or set form to \"redact\" or \"narrate\" so this content is left out; an item marked \"(target: …)\" protects only that target):\n"
		for _, r := range never {
			aim := ""
			if r.Target != "" {
				aim = " (target: " + r.Target + ")"
			}
			neverBlock += fmt.Sprintf("- %s: %s%s\n", r.Title, strings.TrimSpace(r.Criteria), aim)
		}
	}
	coverageBlock := ""
	if len(coverage) > 0 {
		coverageBlock = "\nAlready captured (skip unless meaningfully NEW information appears in the log):\n"
		for _, t := range coverage {
			coverageBlock += "- " + t + "\n"
		}
	}

	prompt := fmt.Sprintf(evaluatePromptTemplate, ruleBlock, neverBlock, coverageBlock, formatNumberedFacts(facts))
	out, err := l.Generate(prompt)
	if err != nil {
		return nil, fmt.Errorf("scan evaluate: %w", err)
	}
	noms, err := parseNominations(out)
	if err != nil {
		// One retry, told what was wrong: an unreadable answer is
		// usually a one-off (prose around the array, a cut-off reply).
		out, gerr := l.Generate(prompt + "\nYour previous answer could not be read (" + err.Error() +
			"). Respond again with ONLY the JSON array, no prose or code fences.\n")
		if gerr != nil {
			return nil, fmt.Errorf("scan evaluate: %w", gerr)
		}
		if noms, err = parseNominations(out); err != nil {
			return nil, fmt.Errorf("%w: %v", ErrUnreadable, err)
		}
	}

	var valid []Nomination
	for _, n := range noms {
		n.Rule = ruleTitle(n.Rule, rules)
		// Collect the cited facts' projects. Deriving n.Project from the
		// first index alone lets a span whose facts mostly belong to a
		// stricter (draft-only) project inherit a laxer project's tag by
		// index order, and that tag then drives auto-share routing — a
		// policy bypass. So set Project only when the span is unambiguous;
		// a mixed span is flagged CrossProject and never auto-shared.
		// A fact with no project counts too: only the global rules and
		// the default project's block cover it, so a span mixing it with
		// project X's facts must not take X's rules (and X's mode:
		// share) along with them.
		projectsSeen := map[string]bool{}
		noProject := false
		for _, idx := range n.FactIndices {
			if idx >= 0 && idx < len(facts) {
				n.SourceIDs = append(n.SourceIDs, string(facts[idx].ID))
				if p := facts[idx].Project; !projects.IsDefault(p) {
					projectsSeen[p] = true
				} else {
					noProject = true
				}
			}
		}
		if len(n.SourceIDs) == 0 || n.Title == "" {
			continue // hallucinated indices or empty nomination: drop
		}
		switch {
		case len(projectsSeen) == 0:
			// Every fact is in no project: route by the default
			// project's rules block, as every other reader names them.
			// "" stays the cross-project mark below.
			n.Project = projects.DefaultProject
		case len(projectsSeen) == 1 && !noProject:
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

// maxMoments is how many moments one evaluator window may nominate, as
// evaluatePromptTemplate tells the model. A moment is one span; a
// moment aimed at several targets is one nomination per target.
const maxMoments = 3

// capMoments keeps the nominations of the first max distinct moments
// (spans), every per-target sibling of each with it, so one answer
// can't stage or auto-share an unbounded number of moments, each with
// its own model calls.
func capMoments(noms []Nomination, max int) []Nomination {
	kept := map[string]bool{}
	var out []Nomination
	for _, n := range noms {
		key := spanHash(n.SourceIDs)
		if !kept[key] {
			if len(kept) == max {
				continue
			}
			kept[key] = true
		}
		out = append(out, n)
	}
	return out
}

// evaluatorBudget caps the facts text in one evaluator prompt.
const evaluatorBudget = 120000

// numberedFact renders the fact at index i with the [i] marker the
// model cites back, clipped at evaluatorReads.
func numberedFact(i int, f types.Fact) string {
	return fmt.Sprintf("[%d] %s", i, distill.FormatFactsWithin([]types.Fact{f}, evaluatorReads))
}

// toolReadChars is how much of a tool call the evaluator reads. A call
// ships as its call line, its output left out (unless a rule keeps it),
// so a long log needn't crowd the window.
const toolReadChars = 2000

// evaluatorReads is how much of f the evaluator reads: toolReadChars of
// a tool call, which ships as its call line, and what a raw share can
// hold (maxRawChars) of anything else, which ships whole: what a person
// or agent wrote, a subagent's report, an imported file. The evaluator
// judges every word of that against the NEVER rules.
func evaluatorReads(f types.Fact) int {
	if sharing.IsToolCall(f) {
		// At least as far as the call ships: a commit message or a
		// written document it keeps is judged like anything else.
		return max(toolReadChars, sharing.AuthoredLen(f.Content))
	}
	return maxRawChars
}

// evaluatorFit is how many of facts, from the first, one evaluator
// prompt holds: at least one, then each that keeps the text within
// evaluatorBudget.
func evaluatorFit(facts []types.Fact) int {
	total := 0
	for i, f := range facts {
		total += len(numberedFact(i, f))
		if i > 0 && total > evaluatorBudget {
			return i
		}
	}
	return len(facts)
}

// formatNumberedFacts renders the facts one evaluator prompt holds;
// callers pass at most evaluatorFit of them, so none is cut.
func formatNumberedFacts(facts []types.Fact) string {
	var b strings.Builder
	for i, f := range facts[:evaluatorFit(facts)] {
		b.WriteString(numberedFact(i, f))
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
			for i := range noms {
				noms[i].normalizeForm()
			}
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

// normalizeForm settles Form: the older boolean answer maps onto it,
// and an unrecognized form ships narrated, the form that keeps
// the least of the original text.
func (n *Nomination) normalizeForm() {
	switch strings.ToLower(strings.TrimSpace(n.Form)) {
	case FormRaw:
		n.Form = FormRaw
	case FormRedact:
		n.Form = FormRedact
	case FormNarrate:
		n.Form = FormNarrate
	case "":
		n.Form = FormRaw
		if n.LegacyDistill {
			n.Form = FormNarrate
		}
	default:
		n.Form = FormNarrate
	}
	// Parts named to hide never ship raw.
	if n.Form == FormRaw && len(n.Redact) > 0 {
		n.Form = FormRedact
	}
}

// hideList is a nomination's "redact" list. A value that isn't a list
// of strings (a bare string, null, a number) decodes as empty rather
// than failing the whole answer: the target's never rules still apply.
type hideList []string

func (h *hideList) UnmarshalJSON(b []byte) error {
	var list []string
	if json.Unmarshal(b, &list) == nil {
		*h = list
	} else {
		*h = nil
	}
	return nil
}

// ruleTitle maps the evaluator's "rule" to a rule's title. A model will
// sometimes copy the whole line it matched ("gotchas: bugs and their
// fixes (target: team)") or keep the quotes the list puts around the
// title; an unknown name would lose the rule's mode and target, so such
// an answer is read as the title it starts with (the longest, when one
// title begins another), and a title in another case as the title.
// Anything else is kept as given: a name that is no rule's, which the
// scan stages under no rule (see ruleless).
func ruleTitle(got string, rules []Rule) string {
	name := strings.TrimSpace(got)
	best, folded := "", ""
	for _, r := range rules {
		t := r.Title
		if name == t {
			return t
		}
		if folded == "" && strings.EqualFold(strings.Trim(name, `"`), t) {
			folded = t
		}
		rest, ok := strings.CutPrefix(strings.TrimPrefix(name, `"`), t)
		if !ok || len(t) <= len(best) {
			continue
		}
		if rest == "" || rest == `"` || strings.HasPrefix(rest, ":") || strings.HasPrefix(rest, `":`) || strings.HasPrefix(rest, " (") {
			best = t
		}
	}
	if best != "" {
		return best
	}
	if folded != "" {
		return folded
	}
	return got
}

// ruleless marks unmatched each nomination whose rule is none of
// rules, the ones the evaluator was given, clearing the rule and
// keeping what it answered in named. A model sometimes answers "rule"
// with something that is no rule's title (another nomination's
// headline, a phrase of its own, nothing at all). The moment is still
// one the model judged worth sharing, so the scan keeps it, but under
// no rule: nothing aims it or shares it without review, and it isn't
// listed under the invented name. They are returned after the matched
// ones, each group in the order given.
func ruleless(noms []Nomination, rules []Rule) []Nomination {
	titles := map[string]bool{}
	for _, r := range rules {
		titles[r.Title] = true
	}
	var matched, unmatched []Nomination
	for _, n := range noms {
		if n.Rule != "" && titles[n.Rule] {
			matched = append(matched, n)
			continue
		}
		n.unmatched, n.named, n.Rule = true, n.Rule, ""
		unmatched = append(unmatched, n)
	}
	return append(matched, unmatched...)
}
