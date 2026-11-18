package distill

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Redaction limits. A redaction stands in for the author's own words,
// so it may only swap out small parts: past these, the text is better
// told as an account (Distill) than shipped full of holes.
const (
	// maxRedactChars bounds the text a redaction call must copy back.
	maxRedactChars = 16000
	// maxHiddenPerPlaceholder bounds the average size of each replaced
	// part: a name or a figure, not a sentence. maxHiddenFraction bounds
	// the share of the text the placeholders replace in all, once they
	// hide more than one part's worth.
	maxHiddenPerPlaceholder = 40
	maxHiddenFraction       = 0.25
)

// Placeholders are the stand-ins a redaction may put where something
// can't be shared. The set is closed: a bracketed word outside it is
// ordinary text and must match the original, so a "placeholder" can't
// carry what it hides (as "[acme-corp]" would).
var Placeholders = []string{
	"[person]", "[client]", "[company]", "[project]", "[amount]", "[number]",
	"[date]", "[email]", "[url]", "[location]", "[redacted]",
}

var placeholderRe = regexp.MustCompile(`\[(person|client|company|project|amount|number|date|email|url|location|redacted)\]`)

// ErrCannotRedact reports that a text can't be shared with only small
// parts replaced: the model declined, or its answer changed more than
// the parts it replaced. Callers fall back to Distill.
var ErrCannotRedact = errors.New("cannot redact")

const redactPromptTemplate = `You redact a passage before it is shared with the author's teammates.

Copy the TEXT below exactly as written, except replace each specific part that must not be shared with one of these placeholders: %s

Rules:
- Replace only the specific words or figures (a name, an amount, an address), never a whole sentence or paragraph.
- Change nothing else: do not fix typos, reword, reformat, summarize, translate, or add anything.
- If hiding what must not be shared would take more than a few short replacements, or the passage is mostly about it, respond with exactly: CANNOT REDACT

MUST NOT BE SHARED:
%s
TEXT:
%s

Respond with ONLY the redacted text (or CANNOT REDACT), no prose or code fences.`

// Redact returns text with the parts hide describes replaced by
// Placeholders, and nothing else changed. The model writes the
// redaction; the result is accepted only if it reads, apart from
// whitespace, as the original with some short parts replaced by
// placeholders — at least one, and no more than a small share of the
// text. Anything else returns ErrCannotRedact. The originals are never
// touched: the caller mints the result as a new fact.
func Redact(l llm.LLM, text string, hide []string) (string, error) {
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("%w: nothing to redact", ErrCannotRedact)
	}
	if len(text) > maxRedactChars {
		return "", fmt.Errorf("%w: text too long to redact (%d chars)", ErrCannotRedact, len(text))
	}
	if len(hide) == 0 {
		return "", fmt.Errorf("%w: nothing named to hide", ErrCannotRedact)
	}
	if !l.CanGenerate() {
		return "", fmt.Errorf("configured LLM does not support generation; set SHMEM_QA_PROVIDER")
	}
	var hb strings.Builder
	for _, h := range hide {
		hb.WriteString("- " + strings.TrimSpace(h) + "\n")
	}
	out, err := l.Generate(fmt.Sprintf(redactPromptTemplate, strings.Join(Placeholders, " "), hb.String(), text))
	if err != nil {
		return "", fmt.Errorf("redact: %w", err)
	}
	out = stripFence(strings.TrimSpace(out), text)
	if strings.Contains(out, "CANNOT REDACT") {
		return "", fmt.Errorf("%w: the model declined", ErrCannotRedact)
	}
	if err := verifyRedaction(text, out); err != nil {
		return "", err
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

// verifyRedaction checks that redacted is original with some short
// parts replaced by placeholders and nothing else changed. Whitespace
// runs compare equal, so reflowed lines pass. The redacted text splits
// at its placeholders into literal pieces, which must appear in the
// original in order, the first at the start and the last at the end,
// each placeholder standing for at least one character between them.
// How much the placeholders hide in total is the original's length
// minus the pieces', whatever the alignment, so the size limits don't
// depend on how the pieces are matched.
func verifyRedaction(original, redacted string) error {
	o := strings.Join(strings.Fields(original), " ")
	r := strings.Join(strings.Fields(redacted), " ")
	locs := placeholderRe.FindAllStringIndex(r, -1)
	if len(locs) == 0 {
		return fmt.Errorf("%w: no placeholder in the answer", ErrCannotRedact)
	}
	pieces := make([]string, 0, len(locs)+1)
	prev := 0
	for _, loc := range locs {
		pieces = append(pieces, r[prev:loc[0]])
		prev = loc[1]
	}
	pieces = append(pieces, r[prev:])

	changed := fmt.Errorf("%w: the answer changes more than the parts it replaces", ErrCannotRedact)
	if !strings.HasPrefix(o, pieces[0]) {
		return changed
	}
	pos := len(pieces[0])
	kept := len(pieces[0])
	last := len(pieces) - 1
	for i := 1; i < last; i++ {
		// Each placeholder hides at least one character, so its next
		// piece starts after pos. The earliest match leaves the most
		// room for the pieces after it.
		if pos+1 > len(o) {
			return changed
		}
		j := strings.Index(o[pos+1:], pieces[i])
		if j < 0 {
			return changed
		}
		pos += 1 + j + len(pieces[i])
		kept += len(pieces[i])
	}
	if len(o)-len(pieces[last]) < pos+1 || !strings.HasSuffix(o, pieces[last]) {
		return changed
	}
	kept += len(pieces[last])

	hidden := len(o) - kept
	if hidden > maxHiddenPerPlaceholder*len(locs) ||
		(hidden > maxHiddenPerPlaceholder && float64(hidden) > maxHiddenFraction*float64(len(o))) {
		return fmt.Errorf("%w: the placeholders hide too much of the text (%d of %d chars)", ErrCannotRedact, hidden, len(o))
	}
	return nil
}
