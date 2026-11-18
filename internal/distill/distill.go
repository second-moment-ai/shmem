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

// distillPrompt frames the drafting task: an account of the session,
// told in order, that keeps each step with whoever took it. The draft
// is a proposal the author can edit before sharing; the prompt
// optimizes for groundedness and for attribution, since a teammate
// reading it needs to know which choices were the person's and which
// were the agent's.
const distillPrompt = `You are writing a short account of a working session, from its raw records, for teammates who were not there.

Tell what happened, in the order it happened, and say who did what. Each record is marked with its source: (user) is the person, (llm) is the AI agent working with them, (tool) is output the agent saw. Refer to the person as "the author" and to the AI as "the agent": what the author asked for, what the agent tried and what came of it, what the author decided and why.

Requirements:
- Ground every statement in the FACTS below. Never invent names, numbers, or outcomes, and never credit the agent with a decision the author made, or the author with one the agent made.
- Keep what was tried and abandoned, and why: teammates learn the most from it. End with where things stand: the result, and anything still open.
- Leave out routine mechanics (file listings, command noise) unless they changed the course of the work.
- Do not include secrets, tokens, keys, or personal details about individuals.
- Plain prose paragraphs, no section headings. About one screen.

Output format:
TITLE: <specific title, under 10 words>

<the account>
`

// FocusInstruction is appended when the user gives an --about topic.
const focusInstruction = "\nFocus only on material related to: %s\n"

// Distill drafts a shareable account of a span of source facts. Facts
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
