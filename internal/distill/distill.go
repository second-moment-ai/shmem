package distill

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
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
// in reported speech, one line per step, each labeled with who took it
// and citing the record it reports. The labels keep every step with
// whoever took it, the citations let each line be placed where its
// record happened, and the reported speech (asked, ran, decided) makes
// it plain the lines paraphrase, so no one is quoted saying words they
// never wrote. The draft is a proposal the author can edit before
// sharing.
const distillPrompt = `You are writing a short record of a working session, from its raw records, for teammates who were not there.

Write it as a transcript in reported speech: one line per step, in the order it happened, each starting with the record it reports and who took it. Each record is numbered [n] and marked with its source: (user) is the person, labeled "User"; (llm) is the AI agent working with them, labeled "Agent"; (tool) is a tool call the agent made and its result.

Example of the shape (not the content):
[0] User asked why the importer drops rows on large files.
[3] Agent ran the importer tests: 3 of 40 fail on files over 10MB.
[7] Agent found the batch size caps each read at 500 rows and raised it in importer.go; the failures stayed.
[9] User decided to switch the importer to streaming.

Requirements:
- Every line starts with the number of the record it reports, in brackets, then "User " or "Agent ", then a verb. A step drawn from several records takes the number of the last one. No other labels.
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
TITLE: ` + titlePlaceholder + `

<the steps, one per line>
`

// titlePlaceholder stands for the title in distillPrompt's output
// format. A draft that hands it back has no title of its own.
const titlePlaceholder = "<specific title, under 10 words>"

// FocusInstruction is appended when the user gives an --about topic.
const focusInstruction = "\nFocus only on material related to: %s\n"

// Line is one step of a narrated record: the index (into the facts it
// was drafted from) of the record it reports, who took the step, and
// its text, label included ("User asked …").
type Line struct {
	Record  int
	Speaker types.Source
	Text    string
}

// Distill drafts a shareable record of a span of source facts as one
// text: one reported-speech line per step, labeled User or Agent. See
// DistillLines. Returns title and body; the caller mints the fact (id,
// author, distilled_from provenance).
func Distill(l llm.LLM, facts []types.Fact, about string, omissions []string) (title, body string, err error) {
	title, lines, err := DistillLines(l, facts, about, omissions)
	if err != nil {
		return "", "", err
	}
	texts := make([]string, len(lines))
	for i, ln := range lines {
		texts[i] = ln.Text
	}
	return title, strings.Join(texts, "\n"), nil
}

var lineRe = regexp.MustCompile(`^\[(\d+)\]\s*(.*)$`)

// DistillLines drafts a shareable record of a span of source facts:
// one reported-speech line per step, labeled User or Agent, each citing
// the record it reports, so it can be placed where that record
// happened. Facts should be in chronological order. omissions are the
// sharer's never-rules (global + target-project), passed through as
// strict content exclusions so the draft never contains what the
// author has said must not leave the machine. A line whose citation is
// missing or out of range takes the line before it's (the first record
// for the first line); its speaker is its label, else its record's.
func DistillLines(l llm.LLM, facts []types.Fact, about string, omissions []string) (string, []Line, error) {
	if len(facts) == 0 {
		return "", nil, fmt.Errorf("no facts to distill")
	}
	if !l.CanGenerate() {
		return "", nil, fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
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
	prompt += "\nFACTS:\n" + formatFacts(facts, true, nil)

	out, err := l.Generate(prompt)
	if err != nil {
		return "", nil, fmt.Errorf("distill: %w", err)
	}
	title, body, err := splitTitle(out)
	if err != nil {
		return "", nil, err
	}
	var lines []Line
	rec := 0
	for _, raw := range strings.Split(body, "\n") {
		text := strings.TrimSpace(raw)
		if text == "" {
			continue
		}
		if m := lineRe.FindStringSubmatch(text); m != nil {
			if n, err := strconv.Atoi(m[1]); err == nil && n < len(facts) {
				rec = n
			}
			text = strings.TrimSpace(m[2])
		}
		speaker := types.Speaker(facts[rec])
		switch {
		case strings.HasPrefix(text, "User "):
			speaker = types.SourceUser
		case strings.HasPrefix(text, "Agent "):
			speaker = types.SourceLLM
		}
		lines = append(lines, Line{Record: rec, Speaker: speaker, Text: text})
	}
	if len(lines) == 0 {
		return "", nil, fmt.Errorf("distill: the draft has no steps")
	}
	return title, lines, nil
}

// FormatFactsForDistill renders facts as timestamped attribution lines
// (a subagent's report is attributed to the agent, see types.Speaker),
// clipped to the distillation budget. Callers pass facts in
// chronological order; when the budget forces a cut, the OLDEST facts
// are dropped — a session's outcome lives at the end, and a distillation
// that reported a stale mid-session state as the result would be wrong,
// not just incomplete. Exported for reuse by the staging evaluator, so
// every LLM surface sees facts the same way.
func FormatFactsForDistill(facts []types.Fact) string { return formatFacts(facts, false, nil) }

// FormatFactsWithin is FormatFactsForDistill with each fact clipped at
// limit(f) characters instead of the distillation's 2,000. A check that
// must read what ships passes the most that can ship, so nothing goes
// out unread.
func FormatFactsWithin(facts []types.Fact, limit func(types.Fact) int) string {
	return formatFacts(facts, false, limit)
}

// formatFacts is FormatFactsForDistill, each line led by the fact's
// index ([n]) when numbered, and each fact clipped at limit(f) (nil:
// maxFactChars).
func formatFacts(facts []types.Fact, numbered bool, limit func(types.Fact) int) string {
	lines := make([]string, len(facts))
	total := 0
	for i, f := range facts {
		content := f.Content
		max := maxFactChars
		if limit != nil {
			max = limit(f)
		}
		if len(content) > max {
			content = content[:max] + " …[clipped]"
		}
		lines[i] = fmt.Sprintf("[%s] (%s) %s\n",
			f.Timestamp.UTC().Format(time.RFC3339), types.Speaker(f), content)
		if numbered {
			lines[i] = fmt.Sprintf("[%d] ", i) + lines[i]
		}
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

// ErrNotADraft reports that the model's reply is not a draft in the
// distill format, so there is nothing to mint from it.
var ErrNotADraft = errors.New("distill: the reply is not a draft")

// titleLineRe matches the draft's title line however the model styled
// the label: any case, as a heading, or in markdown emphasis that closes
// before or after the colon. It captures the opening emphasis, the
// emphasis closed before the colon, and the rest of the line.
var titleLineRe = regexp.MustCompile(`(?i)^#*\s*([*_]*)title([*_]*)\s*:(.*)$`)

// splitTitle separates the TITLE: line from the body. A reply that
// doesn't open with a title line is not a draft at all: the model
// declined, or asked a question, and minting its words would stage (or
// auto-share) them as if they were a record of the session. The same
// goes for a title that is still the template's placeholder. Both fail
// with ErrNotADraft. What only dresses a real draft is looked past: a
// reasoning block before it, a code fence around it, and a restyled
// label ("Title:", "**TITLE:**"). An empty title over a real body is a
// formatting slip too, and gets a title from the first heading or a
// stub.
func splitTitle(out string) (string, string, error) {
	first, rest, _ := strings.Cut(unwrapDraft(out), "\n")
	m := titleLineRe.FindStringSubmatch(strings.TrimSpace(first))
	if m == nil {
		return "", "", fmt.Errorf("%w: it has no TITLE: line", ErrNotADraft)
	}
	title := strings.TrimSpace(m[3])
	if open := m[1]; open != "" && m[2] == "" {
		// Emphasis opened before the label and not closed before the
		// colon closes right after it ("**TITLE:** x") or at the end of
		// the line ("**TITLE: x**").
		if strings.HasPrefix(title, open) {
			title = strings.TrimSpace(strings.TrimPrefix(title, open))
		} else {
			title = strings.TrimSpace(strings.TrimSuffix(title, open))
		}
	}
	body := strings.TrimSpace(rest)
	if isPlaceholderTitle(title) {
		return "", "", fmt.Errorf("%w: its title is the template placeholder %q", ErrNotADraft, title)
	}
	if title == "" {
		title = firstHeading(body)
		if title == "" {
			title = "Untitled note"
		}
	}
	return title, body, nil
}

// unwrapDraft returns the model's reply without what some models put
// around a draft: a leading <think>…</think> reasoning block, which not
// every provider strips, and a code fence around the whole reply.
func unwrapDraft(out string) string {
	out = strings.TrimSpace(out)
	if strings.HasPrefix(out, "<think>") {
		if _, after, ok := strings.Cut(out, "</think>"); ok {
			out = strings.TrimSpace(after)
		}
	}
	if strings.HasPrefix(out, "```") {
		_, out, _ = strings.Cut(out, "\n")
		out = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(out), "```"))
	}
	return out
}

// isPlaceholderTitle reports whether title is the prompt's own
// placeholder copied back: the word TITLE, or the template's
// angle-bracketed text. Only that text: a real title can open and close
// with angle brackets of its own ("<Suspense> flickers inside <Router>").
func isPlaceholderTitle(title string) bool {
	return strings.EqualFold(title, "TITLE") || strings.EqualFold(title, titlePlaceholder)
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
