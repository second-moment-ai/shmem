package distill

import (
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Distillation limits. Facts are clipped per-fact and the whole context
// is capped so a tool-output-heavy window can't blow the prompt.
const (
	maxFactChars    = 2000
	maxContextChars = 120000
)

// distillPrompt frames the drafting task. The draft is a *proposal* —
// the author edits it before sharing; the prompt optimizes for
// groundedness and for capturing decisions + rationale + dead-ends (the
// knowledge git and transcripts don't hold well).
const distillPrompt = `You are distilling a working session's raw records into a short, shareable team note.

Write a draft the author will review and edit before sharing with teammates. Requirements:
- Ground every statement in the FACTS below. Never invent names, numbers, or outcomes.
- Capture what a teammate needs: the outcome, the decisions made and WHY, approaches tried and rejected (dead-ends are the most valuable part), and open follow-ups.
- Omit routine mechanics (file listings, command noise) unless they carry a decision.
- Do not include secrets, tokens, keys, or personal details about individuals.
- Length: about one screen of markdown.

Output format — exactly this structure:
TITLE: <specific title, under 10 words>

## Outcome
<what was achieved or concluded>

## Decisions
<each decision with its rationale>

## Dead-ends tried
<approaches attempted and why they were abandoned; write "None recorded." if none>

## Follow-ups
<open questions or next steps; write "None." if none>
`

// FocusInstruction is appended when the user gives an --about topic.
const focusInstruction = "\nFocus only on material related to: %s\n"

// Distill drafts a shareable fact from a span of source facts. Facts
// should be in chronological order. omissions are the sharer's never-
// rules (global + target-project), passed through as strict content
// exclusions so the draft never contains what the author has said must
// not leave the machine. Returns title and body; the caller mints the
// fact (id, author, distilled_from provenance).
func Distill(l llm.LLM, facts []types.Fact, about string, omissions []string) (title, body string, err error) {
	if len(facts) == 0 {
		return "", "", fmt.Errorf("no facts to distill")
	}
	if !l.CanGenerate() {
		return "", "", fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
	}

	prompt := distillPrompt
	if about != "" {
		prompt += fmt.Sprintf(focusInstruction, about)
	}
	if len(omissions) > 0 {
		prompt += "\nSTRICT OMISSIONS — the author forbids sharing the following; leave it out entirely (do not summarize or allude to it):\n"
		for _, o := range omissions {
			prompt += "- " + o + "\n"
		}
	}
	prompt += "\nFACTS:\n" + FormatFactsForDistill(facts)

	out, err := l.Generate(prompt)
	if err != nil {
		return "", "", fmt.Errorf("distill: %w", err)
	}
	return splitTitle(out)
}

// FormatFactsForDistill renders facts as timestamped attribution lines,
// clipped to the distillation budget. Callers pass facts in
// chronological order; when the budget forces a cut, the OLDEST facts
// are dropped — a session's outcome lives at the end, and a distillation
// that reported a stale mid-session state as the result would be wrong,
// not just incomplete. Exported for reuse by the staging evaluator, so
// every LLM surface sees facts the same way.
func FormatFactsForDistill(facts []types.Fact) string {
	lines := make([]string, len(facts))
	total := 0
	for i, f := range facts {
		content := f.Content
		if len(content) > maxFactChars {
			content = content[:maxFactChars] + " …[clipped]"
		}
		lines[i] = fmt.Sprintf("[%s] (%s) %s\n",
			f.Timestamp.UTC().Format(time.RFC3339), f.Source, content)
		total += len(lines[i])
	}
	start := 0
	for start < len(lines) && total > maxContextChars {
		total -= len(lines[start])
		start++
	}
	var b strings.Builder
	if start > 0 {
		b.WriteString("…[context budget reached; earlier facts omitted]\n")
	}
	for _, line := range lines[start:] {
		b.WriteString(line)
	}
	return b.String()
}

// splitTitle separates the TITLE: line from the body.
func splitTitle(out string) (string, string, error) {
	out = strings.TrimSpace(out)
	first, rest, _ := strings.Cut(out, "\n")
	hadTitleLine := strings.HasPrefix(strings.TrimSpace(first), "TITLE:")
	title := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(first), "TITLE:"))
	if title == "" || !hadTitleLine {
		// Model skipped (or emptied) the TITLE line; synthesize one
		// from the first heading or fall back to a stub. Never fail
		// the draft over formatting — the author edits it anyway.
		title = firstHeading(out)
		if title == "" {
			title = "Untitled note"
		}
		body := out
		if hadTitleLine {
			// Don't leave a dangling bare "TITLE:" line atop the body.
			body = strings.TrimSpace(rest)
		}
		return title, body, nil
	}
	return title, strings.TrimSpace(rest), nil
}

func firstHeading(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if h := strings.TrimLeft(line, "# "); h != line && h != "" {
			return h
		}
	}
	return ""
}
