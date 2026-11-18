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

// distillPrompt frames the drafting task: a transcript of the session
// in reported speech, one line per step, each labeled with who took it.
// The labels keep every step with whoever took it, and the reported
// speech (asked, ran, decided) makes it plain the lines paraphrase, so
// no one is quoted saying words they never wrote. The draft is a
// proposal the author can edit before sharing.
const distillPrompt = `You are writing a short record of a working session, from its raw records, for teammates who were not there.

Write it as a transcript in reported speech: one line per step, in the order it happened, each starting with who took it. Each record is marked with its source: (user) is the person, labeled "User"; (llm) is the AI agent working with them, labeled "Agent"; (tool) is a tool call the agent made and its result.

Example of the shape (not the content):
User asked why the importer drops rows on large files.
Agent ran the importer tests: 3 of 40 fail on files over 10MB.
Agent found the batch size caps each read at 500 rows and raised it in importer.go; the failures stayed.
User decided to switch the importer to streaming.

Requirements:
- Every line starts with "User " or "Agent ", then a verb. No other labels.
- A User line is one thing the person said: their consecutive records make one line. A User line always starts a new turn and never carries the Agent's work.
- An Agent turn may take several lines, one per meaningful step (ran, edited, found, proposed, filed). A tool call appears only as the action in a step ("Agent ran make test: 3 failures in internal/qa"), never as its own label or as a quoted dump.
- Leave out routine reads, listings, and searches unless they found something that changed the course of the work.
- Reported speech with a summarizing verb (asked, said, decided, tried, ran, found, proposed). Never put quotation marks around words nobody wrote verbatim.
- Keep code identifiers, file names, commands, and numbers exactly as written.
- Ground every line in the FACTS below. Never invent names, numbers, or outcomes, and never credit the Agent with a decision the User made, or the User with one the Agent made.
- Keep what was tried and abandoned, and why.
- Do not include secrets, tokens, keys, or personal details about individuals.
- No headings, bullets, blank lines, or commentary beyond the steps. About one screen at most.

Output format:
TITLE: <specific title, under 10 words>

<the steps, one per line>
`

// FocusInstruction is appended when the user gives an --about topic.
const focusInstruction = "\nFocus only on material related to: %s\n"

// Distill drafts a shareable record of a span of source facts: one
// reported-speech line per step, labeled User or Agent. A draft that
// breaks that shape (checkTranscript) is asked for once more, told
// what was wrong; a second miss is an error, like a failed call. Facts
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

	var shapeErr error
	for attempt := 0; attempt < 2; attempt++ {
		p := prompt
		if shapeErr != nil {
			p += "\nYour previous answer broke the format (" + shapeErr.Error() + "). Follow it exactly.\n"
		}
		out, err := l.Generate(p)
		if err != nil {
			return "", "", fmt.Errorf("distill: %w", err)
		}
		title, body, _ = splitTitle(out)
		if shapeErr = checkTranscript(body); shapeErr == nil {
			return title, body, nil
		}
	}
	return "", "", fmt.Errorf("distill: %w", shapeErr)
}

// checkTranscript reports how body breaks the transcript shape: every
// non-blank line starts with "User " or "Agent ", and no two User
// lines are adjacent (one person's consecutive records are one line).
func checkTranscript(body string) error {
	prevUser, lines := false, 0
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		lines++
		switch {
		case strings.HasPrefix(line, "User "):
			if prevUser {
				return fmt.Errorf("two User lines in a row: %.60q", line)
			}
			prevUser = true
		case strings.HasPrefix(line, "Agent "):
			prevUser = false
		default:
			return fmt.Errorf("a line that doesn't start with User or Agent: %.60q", line)
		}
	}
	if lines == 0 {
		return fmt.Errorf("no lines")
	}
	return nil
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
