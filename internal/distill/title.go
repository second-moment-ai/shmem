package distill

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// A nomination's headline is written by the scan, from the span as the
// evaluator read it. What ships can say less: tool output is left out,
// a redaction cuts sentences. A headline stating a finding the shipped
// text no longer holds tells readers something the note doesn't, so a
// span that ships changed is titled again, from what ships.

// TitlePromptLead opens a title prompt (tests route on it).
const TitlePromptLead = "You write the headline of a note before it is shared with a team."

const titlePrompt = TitlePromptLead + `

Requirements:
- Under 10 words, specific, in the note's own terms.
- State only what the TEXT below says. Where it reads [output omitted] or [omitted], or shows a placeholder such as [client] or [url], something was left out on purpose: never name it, guess at it, or describe what it found.
- A tool call with its output left out shows what was run, not what it found.
- A line that ends in " …" was cut short: what came after the cut is not in the TEXT.
%s
TEXT:
%s

Respond with ONLY one line: TITLE: ` + titlePlaceholder

const titleKeep = `- The note's current headline is below. Keep it, word for word, if the TEXT supports all of it. Otherwise write one the TEXT supports; a name, figure or finding the TEXT does not hold must not appear.

CURRENT HEADLINE: %s
`

// maxTitleChars bounds a headline a model wrote: anything longer is an
// answer that isn't one.
const maxTitleChars = 160

// Title asks for a headline of text, a nomination's records as they
// ship. current, if set, is the headline it has, kept when the text
// supports it. An answer that isn't a headline is an error: the caller
// keeps what it had.
func Title(l llm.LLM, text, current string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("title: nothing to title")
	}
	if !l.CanGenerate() {
		return "", fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
	}
	if len(text) > maxRedactChars {
		text = text[:maxRedactChars]
	}
	keep := ""
	if current = strings.Join(strings.Fields(current), " "); current != "" {
		keep = fmt.Sprintf(titleKeep, current)
	}
	out, err := l.Generate(fmt.Sprintf(titlePrompt, keep, text))
	if err != nil {
		return "", fmt.Errorf("title: %w", err)
	}
	for _, line := range strings.Split(out, "\n") {
		if t := titleLine(line); t != "" {
			return t, nil
		}
	}
	return "", fmt.Errorf("title: the answer has no TITLE line")
}

var titleAnswerRe = regexp.MustCompile(`(?i)^\s*#*\s*[*_]*title[*_]*\s*:\s*(.*)$`)

// titleLine is the headline on a "TITLE: …" line, "" when line isn't
// one or holds no usable headline.
func titleLine(line string) string {
	m := titleAnswerRe.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	t := strings.Trim(m[1], " \t*_\"“”")
	if t == "" || len(t) > maxTitleChars || isPlaceholderTitle(t) || strings.HasPrefix(t, "<") {
		return ""
	}
	return t
}
