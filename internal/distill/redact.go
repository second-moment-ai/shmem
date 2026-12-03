package distill

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Redaction limits. A redaction stands in for the author's own words,
// so it may only swap out small parts or drop whole sentences: past
// these, the text is better narrated (Distill) than shipped
// full of holes.
const (
	// maxRedactChars bounds the text a redaction call reads.
	maxRedactChars = 64000
	// maxWordHidden bounds what one word-level placeholder ([client],
	// [amount], …) may stand for: a name or a figure, not a sentence.
	// maxWordHiddenAvg bounds their average, and maxWordHiddenFraction
	// the share of the text they replace in all, once they hide more
	// than one part's worth.
	maxWordHidden         = 80
	maxWordHiddenAvg      = 40
	maxWordHiddenFraction = 0.25
	// A redaction keeps at least minKeptFraction of the original's
	// characters, or minKeptChars of them when that is less: enough of
	// the author's own text to be worth sharing as such.
	minKeptFraction = 0.30
	minKeptChars    = 2000
)

// CopyMark is where a per-target copy left out another target's part
// before redaction (it becomes Omitted after). Text after it starts a
// sentence, as text after Omitted does.
const CopyMark = "⟦omitted⟧"

// Omitted is the placeholder for one or more whole sentences or
// paragraphs left out: one that holds what the rules keep back, an
// offer to do more, a tool-output dump.
const Omitted = "[omitted]"

// Placeholders are the stand-ins a redaction may put where something
// can't be shared. The set is closed: a bracketed word outside it is
// ordinary text and must match the original, so a "placeholder" can't
// carry what it hides (as "[acme-corp]" would).
var Placeholders = []string{
	"[person]", "[client]", "[company]", "[project]", "[amount]", "[number]",
	"[date]", "[email]", "[url]", "[location]", "[redacted]", Omitted,
}

var placeholderRe = regexp.MustCompile(`\[(person|client|company|project|amount|number|date|email|url|location|redacted|omitted)\]`)

// ErrCannotRedact reports that a text can't be shared with only small
// parts replaced or whole sentences left out: the model declined, or
// its answer changed more than that. Callers fall back to Distill.
var ErrCannotRedact = errors.New("cannot redact")

const redactPromptTemplate = `You redact a passage before it is shared.

Copy the TEXT below exactly as written, except:
- Replace each specific word or figure that MUST NOT BE SHARED (below) names with one of these placeholders: %s. A name, number, or path is not a secret unless that list says so; everything else stays as written.
- Replace each whole sentence or paragraph that must not be shared, or that is noise (tool output, logs, long diffs, an offer to do more work), with %s. One %s may stand for several consecutive sentences or paragraphs. Never cut a sentence in half.
%sRules:
- Change nothing else: do not fix typos, reword, reformat, summarize, translate, or add anything.
- If what can be shared is only a small part of the passage, respond with exactly: CANNOT REDACT

MUST NOT BE SHARED:
%s
TEXT:
%s

Respond with ONLY the redacted text (or CANNOT REDACT), no prose or code fences.`

// Redact returns text with the parts hide describes replaced by
// Placeholders and nothing else changed. maxChars > 0 also asks for
// the result to fit in that many characters, by leaving out noise
// with Omitted; a result that doesn't fit is refused. The model writes
// the redaction; it is accepted only if verifyRedaction passes. The
// originals are never touched: the caller mints the result as a new
// fact.
func Redact(l llm.LLM, text string, hide []string, maxChars int) (string, error) {
	return redact(l, text, hide, maxChars, "")
}

// recordMarker opens each record in the text RedactRecords redacts. It
// sits on a line of its own, so the verifier sees a line break on each
// side and an Omitted can stop at it.
func recordMarker(i int) string { return fmt.Sprintf("<<record %d>>", i+1) }

var recordMarkerRe = regexp.MustCompile(`(?m)^<<record (\d+)>>[ \t]*$`)

// RedactRecords is Redact for a span of records (a person's messages,
// an agent's replies, tool calls), redacted together in one call so the
// model sees their context, and returned one by one so each can ship as
// its own record. A record with nothing left is Omitted.
//
// Each record is verified on its own, so one the model got wrong
// doesn't throw away the others: the records that fail are asked for
// once more, told what was wrong with each, and any that fail again are
// returned with their error in failed (and "" in redacted) for the
// caller to handle on their own. The floor (enough of the span kept)
// and the raw cap apply to the span as a whole, counting a failed
// record as kept by nothing; either one failing, the model declining,
// or a garbled answer, fails the whole call.
//
// title is a headline for the span as redacted, which the same call is
// asked for: "" when the answer gave none (see Title).
func RedactRecords(l llm.LLM, records []string, hide []string, maxChars int) (redacted []string, failed []error, title string, err error) {
	redacted = make([]string, len(records))
	failed = make([]error, len(records))
	todo := make([]int, len(records))
	for i := range records {
		todo[i] = i
	}
	retry := ""
	for attempt := 0; attempt < 2 && len(todo) > 0; attempt++ {
		sub := make([]string, len(todo))
		for k, i := range todo {
			sub[k] = records[i]
		}
		limit := maxChars
		if attempt > 0 {
			limit = 0 // the cap is the span's; a retry asks for a few records
		}
		got, headline, aerr := askRecords(l, sub, hide, limit, retry)
		if aerr != nil {
			if attempt == 0 {
				return nil, nil, "", aerr
			}
			break // the records that failed before keep their errors
		}
		if attempt == 0 {
			title = headline
		}
		var next []int
		var notes []string
		for k, i := range todo {
			if verr := verifyRecord(records[i], got[k]); verr != nil {
				failed[i] = verr
				next = append(next, i)
				notes = append(notes, fmt.Sprintf("record %d: %v", len(next), verr))
				continue
			}
			redacted[i], failed[i] = got[k], nil
		}
		todo = next
		retry = "- Your previous answer for these records could not be used, for the reasons below. Copy each exactly as written except the parts you replace with placeholders; change nothing else.\n"
		for _, n := range notes {
			retry += "  - " + n + "\n"
		}
	}

	var span partStats
	out := 0
	for i, r := range records {
		if failed[i] != nil {
			span.total += len(normalize(r).s) // kept by nothing
			continue
		}
		st, _ := verifyRecordParts(r, redacted[i])
		span.add(st)
		out += len(redacted[i])
	}
	if err := span.limits(); err != nil {
		return nil, nil, "", err
	}
	if maxChars > 0 && out > maxChars {
		return nil, nil, "", fmt.Errorf("%w: still %d chars, over the %d limit", ErrCannotRedact, out, maxChars)
	}
	return redacted, failed, title, nil
}

// askRecords asks for a redaction of records, marked, and splits the
// answer back into them, unverified. A first ask (no retry) also asks
// for a headline of what's left, on a line before the first record.
func askRecords(l llm.LLM, records []string, hide []string, maxChars int, retry string) ([]string, string, error) {
	var b strings.Builder
	for i, r := range records {
		if i > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(recordMarker(i) + "\n" + strings.TrimSpace(r))
	}
	extra := "- Each line of the form <<record N>> marks where a record starts. Copy every one of them exactly, on its own line; never let " +
		Omitted + " stand for one. A record with nothing left that can be shared becomes just " + Omitted + ".\n" +
		"- Keep each message the person wrote, and the first line of each tool call (the call itself, such as [Bash] go test ./...), unless it holds something that must not be shared; in a call line, replace just that part with a placeholder where you can. Only output, logs, long diffs and offers to do more work are noise.\n"
	if maxChars > 0 && b.Len() > maxChars {
		extra += "- To fit, shorten a long message or report by leaving out sentences inside it, keeping its conclusion, rather than dropping it whole.\n"
	}
	if retry == "" {
		extra += "- Before the first <<record 1>> line, and nowhere else, add one line of your own: TITLE: " + titlePlaceholder +
			". It is the headline of the passage as you leave it: it states only what the redacted text still says, never what a placeholder or " +
			Omitted + " hides, and never what only left-out tool output showed.\n"
	}
	out, err := ask(l, b.String(), hide, maxChars, extra+retry, retry != "")
	if err != nil {
		return nil, "", err
	}
	locs := recordMarkerRe.FindAllStringSubmatchIndex(out, -1)
	if len(locs) != len(records) {
		return nil, "", fmt.Errorf("%w: the answer has %d of the %d record markers", ErrCannotRedact, len(locs), len(records))
	}
	title := ""
	if retry == "" {
		for _, line := range strings.Split(out[:locs[0][0]], "\n") {
			if title = titleLine(line); title != "" {
				break
			}
		}
	}
	got := make([]string, len(records))
	for i, loc := range locs {
		if out[loc[2]:loc[3]] != fmt.Sprint(i+1) {
			return nil, "", fmt.Errorf("%w: the record markers are out of order", ErrCannotRedact)
		}
		end := len(out)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		got[i] = strings.TrimSpace(out[loc[1]:end])
		if got[i] == "" {
			got[i] = Omitted
		}
	}
	return got, title, nil
}

// verifyRecord checks one record of a redacted span: left as it was,
// or changed only by placeholders (verifyParts, without the floor,
// which applies to the span).
func verifyRecord(original, redacted string) error {
	_, err := verifyRecordParts(original, redacted)
	return err
}

// verifyRecordParts is verifyParts for one record, counting a record
// left as it was as wholly kept.
func verifyRecordParts(original, redacted string) (partStats, error) {
	o := normalize(original)
	if o.s == strings.Join(strings.Fields(redacted), " ") {
		return partStats{kept: len(o.s), total: len(o.s)}, nil
	}
	return verifyParts(original, redacted)
}

func redact(l llm.LLM, text string, hide []string, maxChars int, extraRule string) (string, error) {
	out, err := ask(l, text, hide, maxChars, extraRule, false)
	if err != nil {
		return "", err
	}
	if err := verifyRedaction(text, out); err != nil {
		return "", err
	}
	if maxChars > 0 && len(text) > maxChars && len(out) > maxChars {
		return "", fmt.Errorf("%w: still %d chars, over the %d limit", ErrCannotRedact, len(out), maxChars)
	}
	return out, nil
}

// ask asks the model for a redaction of text and returns its answer,
// unverified: the prompt, the fence stripped, and a refusal turned into
// ErrCannotRedact. A retry is asked even with nothing named to hide: the
// first attempt was a trim, and the cap is the span's, not the retry's.
func ask(l llm.LLM, text string, hide []string, maxChars int, extraRule string, retry bool) (string, error) {
	trim := maxChars > 0 && len(text) > maxChars
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%w: nothing to redact", ErrCannotRedact)
	}
	if len(text) > maxRedactChars {
		return "", fmt.Errorf("%w: text too long to redact (%d chars)", ErrCannotRedact, len(text))
	}
	if len(hide) == 0 && !trim && !retry {
		return "", fmt.Errorf("%w: nothing named to hide", ErrCannotRedact)
	}
	if !l.CanGenerate() {
		return "", fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
	}
	var hb strings.Builder
	for _, h := range hide {
		hb.WriteString("- " + strings.TrimSpace(h) + "\n")
	}
	if hb.Len() == 0 {
		hb.WriteString("(nothing beyond noise)\n")
	}
	trimNote := ""
	if trim {
		trimNote = fmt.Sprintf("- The text is %d characters; the result must be under %d. Leave out the noise with %s until it fits, keeping what a teammate needs.\n",
			len(text), maxChars, Omitted)
	}
	words := strings.Join(Placeholders[:len(Placeholders)-1], " ")
	out, err := l.Generate(fmt.Sprintf(redactPromptTemplate, words, Omitted, Omitted, trimNote+extraRule, hb.String(), text))
	if err != nil {
		return "", fmt.Errorf("redact: %w", err)
	}
	out = stripFence(strings.TrimSpace(out), text)
	if strings.Contains(out, "CANNOT REDACT") {
		return "", fmt.Errorf("%w: the model declined", ErrCannotRedact)
	}
	return out, nil
}

// stripFence removes a code fence the model wrapped its answer in,
// unless the original text itself starts with one.
func stripFence(out, original string) string {
	if !strings.HasPrefix(out, "```") || strings.HasPrefix(strings.TrimSpace(original), "```") {
		return out
	}
	_, rest, ok := strings.Cut(out, "\n")
	if !ok {
		return out
	}
	return strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "```"))
}

// normalized is a text with each whitespace run collapsed to one
// space (as strings.Fields splits it), remembering which of those
// spaces stood for a line break.
type normalized struct {
	s      string
	breaks map[int]bool // index of a space that replaced a line break
}

func normalize(text string) normalized {
	n := normalized{breaks: map[int]bool{}}
	var b strings.Builder
	gap, gapBreak := false, false
	for _, r := range text {
		if unicode.IsSpace(r) {
			gap = gap || b.Len() > 0
			gapBreak = gapBreak || r == '\n'
			continue
		}
		if gap {
			if gapBreak {
				n.breaks[b.Len()] = true
			}
			b.WriteByte(' ')
		}
		gap, gapBreak = false, false
		b.WriteRune(r)
	}
	n.s = b.String()
	return n
}

// sentenceStart reports whether a part hidden from i on begins a
// sentence: the start of the text, or just after a line break or a
// sentence's closing punctuation (and any closing quotes or brackets).
func (n normalized) sentenceStart(i int) bool {
	if i == 0 {
		return true
	}
	if n.s[i-1] != ' ' {
		return false
	}
	return n.breaks[i-1] || closesSentence(n.s[:i-1])
}

// sentenceEnd reports whether a part hidden up to j ends a sentence:
// the end of the text, or closing punctuation (and any closing quotes
// or brackets after it) or a line break next.
func (n normalized) sentenceEnd(j int) bool {
	if j == len(n.s) {
		return true
	}
	if n.s[j] != ' ' {
		return false
	}
	return n.breaks[j] || closesSentence(n.s[:j])
}

// closesSentence reports whether s ends a sentence: closing
// punctuation, optionally followed by closing quotes or brackets, as in
// `done.)` or `ready?"`.
func closesSentence(s string) bool {
	// A run left out ends one: text after a mark starts afresh.
	if strings.HasSuffix(s, Omitted) || strings.HasSuffix(s, CopyMark) {
		return true
	}
	// Closing quotes and brackets, and markdown emphasis or code marks,
	// may follow the punctuation: `done.)`, `ready?"`, `split-brain.**`.
	s = strings.TrimRight(s, ")]}\"'”’*_`~")
	return s != "" && strings.ContainsRune(".!?:", rune(s[len(s)-1]))
}

// verifyRedaction checks that redacted is original with some parts
// replaced by placeholders and nothing else changed. Whitespace runs
// compare equal, so reflowed lines pass. The redacted text splits at
// its placeholders into literal pieces, which must appear in the
// original in order, the first at the start and the last at the end,
// each placeholder standing for at least one character between them:
//   - a word placeholder ([client], [amount], …) for at most
//     maxWordHidden characters, within the average and share limits;
//   - Omitted for whole sentences or paragraphs: what it hides starts
//     and ends at a sentence or line boundary of the original.
//
// At least one placeholder is required, and the pieces kept must reach
// the minKept floor.
func verifyRedaction(original, redacted string) error {
	st, err := verifyParts(original, redacted)
	if err != nil {
		return err
	}
	return st.limits()
}

// partStats is what a verified redaction hid: kept and total count the
// original's characters (whitespace runs as one), wordHidden those
// behind word placeholders, words how many there were.
type partStats struct{ kept, total, wordHidden, words int }

func (a *partStats) add(b partStats) {
	a.kept, a.total, a.wordHidden, a.words = a.kept+b.kept, a.total+b.total, a.wordHidden+b.wordHidden, a.words+b.words
}

// limits holds a redaction, or a span's redacted records together, to
// the bounds measured over the whole text: the word placeholders' average
// and share of it, and the floor on what's kept. (Measured per record, a
// short message naming two people and a company would fail the share.)
func (st partStats) limits() error {
	if st.wordHidden > maxWordHiddenAvg*st.words ||
		(st.wordHidden > maxWordHiddenAvg && float64(st.wordHidden) > maxWordHiddenFraction*float64(st.total)) {
		return fmt.Errorf("%w: the word placeholders hide too much of the text (%d of %d chars)", ErrCannotRedact, st.wordHidden, st.total)
	}
	return keptEnough(st.kept, st.total)
}

// keptEnough is the floor a redaction must reach: at least
// minKeptFraction of the original's characters, or minKeptChars.
func keptEnough(kept, total int) error {
	if float64(kept) < minKeptFraction*float64(total) && kept < minKeptChars {
		return fmt.Errorf("%w: too little of the text is kept (%d of %d chars)", ErrCannotRedact, kept, total)
	}
	return nil
}

// adjacentOmittedRe matches a run of Omitted marks with nothing but
// space between them: one mark for several left-out parts.
var adjacentOmittedRe = regexp.MustCompile(`\[omitted\](\s*\[omitted\])+`)

// verifyParts is verifyRedaction without the bounds measured over the
// whole text (see partStats.limits): it checks that redacted is original
// with parts replaced by placeholders and nothing else changed, each
// placeholder within its own bounds, and returns what was hidden.
func verifyParts(original, redacted string) (partStats, error) {
	o := normalize(original)
	r := strings.Join(strings.Fields(redacted), " ")
	// Marks side by side stand for one run of left-out text, as where a
	// copy's own mark and the sentence after it were both left out.
	r = adjacentOmittedRe.ReplaceAllString(r, Omitted)
	locs := placeholderRe.FindAllStringIndex(r, -1)
	if len(locs) == 0 {
		return partStats{total: len(o.s)}, fmt.Errorf("%w: no placeholder in the answer", ErrCannotRedact)
	}
	pieces := make([]string, 0, len(locs)+1)
	omitted := make([]bool, len(locs))
	prev := 0
	for i, loc := range locs {
		pieces = append(pieces, r[prev:loc[0]])
		omitted[i] = r[loc[0]:loc[1]] == Omitted
		prev = loc[1]
	}
	pieces = append(pieces, r[prev:])

	changed := func() error {
		return fmt.Errorf("%w: the answer changes more than the parts it replaces%s", ErrCannotRedact, unmatched(o.s, pieces))
	}
	if !strings.HasPrefix(o.s, pieces[0]) {
		return partStats{total: len(o.s)}, changed()
	}
	hidden, ok := alignPieces(o, pieces, omitted)
	if !ok {
		return partStats{total: len(o.s)}, changed()
	}

	kept := len(o.s)
	words, wordHidden := 0, 0
	for i, h := range hidden {
		kept -= h
		if !omitted[i] {
			words++
			wordHidden += h
		}
	}
	return partStats{kept: kept, total: len(o.s), wordHidden: wordHidden, words: words}, nil
}

// unmatched says where a redaction that didn't verify departs from the
// original, for the reason recorded with it: the first kept piece that
// isn't in the original in order (the model reworded it), or, when every
// piece is there, that a placeholder hides the wrong span (more than a
// word, or a cut that isn't at a sentence or line boundary).
func unmatched(original string, pieces []string) string {
	const max = 80
	pos := 0
	for i, p := range pieces {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		at := strings.Index(original[pos:], p)
		if i == 0 && !strings.HasPrefix(original, p) {
			at = -1
		}
		if at < 0 {
			if len(p) > max {
				cut := max
				for cut > 0 && !utf8.RuneStart(p[cut]) {
					cut--
				}
				p = p[:cut] + "…"
			}
			return fmt.Sprintf(" (%q isn't in the original there)", p)
		}
		pos += at + len(p)
	}
	return " (a placeholder hides more than a word, or a cut doesn't fall at a sentence or line boundary)"
}

// alignPieces finds where each placeholder's hidden part lies, given
// that pieces[0] is a prefix of o.s: every placeholder hides at least
// one character, within its kind's limits, and the last piece ends the
// text. It searches every occurrence of each piece (a short piece can
// appear many times), remembering dead ends. Returns the hidden length
// behind each placeholder.
func alignPieces(o normalized, pieces []string, omitted []bool) ([]int, bool) {
	hidden := make([]int, len(omitted))
	dead := map[[2]int]bool{}
	last := len(pieces) - 1
	var match func(i, start int) bool
	// match places placeholder i-1's hidden part from start, then
	// pieces[i] after it.
	match = func(i, start int) bool {
		key := [2]int{i, start}
		if dead[key] {
			return false
		}
		fits := func(end int) bool {
			if !omitted[i-1] {
				return end-start <= maxWordHidden
			}
			// Trim the spaces at its edges: the boundary is the text's.
			a, b := start, end
			for a < b && o.s[a] == ' ' {
				a++
			}
			for b > a && o.s[b-1] == ' ' {
				b--
			}
			return a < b && o.sentenceStart(a) && o.sentenceEnd(b)
		}
		if i == last {
			end := len(o.s) - len(pieces[i])
			if end >= start+1 && strings.HasSuffix(o.s, pieces[i]) && fits(end) {
				hidden[i-1] = end - start
				return true
			}
			dead[key] = true
			return false
		}
		for from := start + 1; from <= len(o.s); {
			j := strings.Index(o.s[from:], pieces[i])
			if j < 0 {
				break
			}
			end := from + j
			if !omitted[i-1] && end-start > maxWordHidden {
				break // later matches only hide more
			}
			if fits(end) && match(i+1, end+len(pieces[i])) {
				hidden[i-1] = end - start
				return true
			}
			from = end + 1
		}
		dead[key] = true
		return false
	}
	return hidden, match(1, len(pieces[0]))
}
