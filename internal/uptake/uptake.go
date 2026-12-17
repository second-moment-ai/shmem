// Package uptake decides whether an agent took up a shmem answer: whether
// its next actions in the same session reuse words that came from the
// facts the answer cited. It is a heuristic over word overlap, not a
// judgement of whether the answer helped.
//
// The rule is pure: it is given the texts and a way to look up how common
// a word is, and holds no store. The store (internal/store, uptake.go)
// finds the texts and records the verdict on the ask's activity_log row.
//
// The words that count are memory-derived: in the answer and in a cited
// fact, but not in the question, the prompt before it, or the agent's own
// replies and tool calls just before the ask, so an agent repeating its
// own words, or carrying on with its own plan, does not count. Only rare words count (common
// ones show up in any next action), plus rare identifiers (paths, hashes,
// names, URLs, numbers), which are specific enough to count alone. An
// identifier is rare when one of its words is: a year, a status code or a
// field name like session_id turns up in tool output all the time.
package uptake

import (
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/rankterms"
)

// The rule's thresholds, window and caps, in one place.
const (
	// NextActions is how many of the agent's facts after the ask are
	// looked at, and Window how long after the ask's fact they may come.
	// The window closes when NextActions facts exist or Window has
	// passed, whichever is first.
	NextActions = 3
	Window      = 15 * time.Minute
	// PriorActions is how many of the agent's facts before the ask, within
	// Window of it, are looked at for words the agent already had.
	PriorActions = 5
	// RareShare is the document frequency below which a word is rare:
	// it appears in fewer than this share of the store's facts.
	RareShare = 0.01
	// MinWordLen is the shortest word that counts, in characters;
	// shorter ones are too general whatever their frequency.
	MinWordLen = 4
	// MaxWords caps the memory-derived words, rarest first.
	MaxWords = 25
	// MinTerms is how many memory-derived words an ask needs, when it
	// has no identifier, for a verdict either way.
	MinTerms = 3
	// MinMatched and MinMatchedShare are how many of the memory-derived
	// words the next actions must reuse to count as taken: at least
	// MinMatched, and at least MinMatchedShare of them.
	MinMatched      = 2
	MinMatchedShare = 0.15
	// MinNumberDigits is the shortest bare number taken as an identifier.
	MinNumberDigits = 3
	// ScanChars bounds how much of each text is read, so one huge tool
	// output costs a bounded amount.
	ScanChars = 32000
)

// Verdict is an ask's uptake, as stored in activity_log.uptake.
type Verdict string

const (
	Taken        Verdict = "taken"
	NotTaken     Verdict = "not_taken"
	Undetermined Verdict = "undetermined"
)

// Reasons an ask is Undetermined, stored in activity_log.uptake_reason.
const (
	ReasonFewTerms     = "few_terms"
	ReasonNoStats      = "no_stats"
	ReasonNoAnswerFact = "no_answer_fact"
	ReasonNoNext       = "no_next"
	ReasonNoCitedFacts = "no_cited_facts"
)

// Input is what the rule reads for one ask.
type Input struct {
	Answer   string   // the answer text, citation markers stripped or not
	Question string   // the ask's question
	Prompt   string   // the user's latest prompt at or before the ask
	Prior    []string // the agent's own replies and tool calls before the ask
	Cited    []string // the content of each cited fact
	Next     []string // the content of the agent's next actions
}

// Stats is what the store's word statistics say: how many facts were
// counted, and in how many of them each word appears.
type Stats struct {
	Docs int64
	DF   map[string]int64
}

// Result is the rule's verdict and what it was decided on.
type Result struct {
	Verdict Verdict
	Reason  string   // set when Undetermined
	Words   []string // memory-derived rare words, rarest first
	Idents  []string // memory-derived identifier keys
	Matched []string // Words the next actions reuse
	Ident   string   // an identifier the next actions reuse, if any
}

// Evaluate applies the rule. stats is called once, with the candidate
// words and the words of the candidate identifiers, and its error is
// returned as is.
func Evaluate(in Input, stats func(words []string) (Stats, error)) (Result, error) {
	if len(in.Cited) == 0 {
		return Result{Verdict: Undetermined, Reason: ReasonNoCitedFacts}, nil
	}
	answer := StripCitations(in.Answer)
	// Each text is scanned on its own, so a long one does not crowd out
	// the rest under ScanChars.
	asked := append([]string{in.Question, in.Prompt}, in.Prior...)

	cands := candidateWords(answer, asked, in.Cited)
	idents := memoryIdents(answer, asked, in.Cited)
	lookup := append([]string(nil), cands...)
	seen := map[string]bool{}
	for _, w := range cands {
		seen[w] = true
	}
	for _, k := range idents {
		for _, w := range keyWords(k) {
			if !seen[w] {
				seen[w] = true
				lookup = append(lookup, w)
			}
		}
	}
	st, err := stats(lookup)
	if err != nil {
		return Result{}, err
	}
	if st.Docs <= 0 {
		return Result{Verdict: Undetermined, Reason: ReasonNoStats}, nil
	}
	r := Result{Words: rareWords(cands, st), Idents: rareIdents(idents, st)}
	if len(r.Words) < MinTerms && len(r.Idents) == 0 {
		r.Verdict, r.Reason = Undetermined, ReasonFewTerms
		return r, nil
	}
	if len(in.Next) == 0 {
		r.Verdict, r.Reason = Undetermined, ReasonNoNext
		return r, nil
	}

	next := map[string]bool{}
	var stream []string
	for _, t := range in.Next {
		ws := rankterms.Words(t, ScanChars)
		stream = append(stream, ws...)
		for _, w := range ws {
			next[w] = true
		}
	}
	for _, w := range r.Words {
		if next[w] {
			r.Matched = append(r.Matched, w)
		}
	}
	joined := " " + strings.Join(stream, " ") + " "
	nextText := strings.Join(in.Next, "\n")
	for _, k := range r.Idents {
		if hasKey(nextText, joined, k) {
			r.Ident = k
			break
		}
	}
	byWords := len(r.Matched) >= MinMatched &&
		float64(len(r.Matched)) >= MinMatchedShare*float64(len(r.Words))
	if byWords || r.Ident != "" {
		r.Verdict = Taken
	} else {
		r.Verdict = NotTaken
	}
	return r, nil
}

// candidateWords are the answer's words that also appear in a cited fact
// and not in the asked texts (question, prompt, prior actions), long
// enough to count, before the rarity filter.
func candidateWords(answer string, asked, cited []string) []string {
	inCited := map[string]bool{}
	for _, c := range cited {
		for _, w := range rankterms.Words(c, ScanChars) {
			inCited[w] = true
		}
	}
	excluded := map[string]bool{}
	for _, a := range asked {
		for _, w := range rankterms.Words(a, ScanChars) {
			excluded[w] = true
		}
	}
	var out []string
	for _, w := range rankterms.DistinctWords(answer, ScanChars) {
		if utf8.RuneCountInString(w) < MinWordLen || !inCited[w] || excluded[w] {
			continue
		}
		out = append(out, w)
	}
	return out
}

// rareWords keeps the candidates under RareShare, rarest first (ties by
// word), at most MaxWords.
func rareWords(cands []string, st Stats) []string {
	var out []string
	for _, w := range cands {
		if isRare(w, st) {
			out = append(out, w)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if st.DF[out[i]] != st.DF[out[j]] {
			return st.DF[out[i]] < st.DF[out[j]]
		}
		return out[i] < out[j]
	})
	if len(out) > MaxWords {
		out = out[:MaxWords]
	}
	return out
}

// rareIdents keeps the identifier keys with at least one rare word. A
// key is in no more facts than its rarest word, so this keeps every key
// that is surely rare, and drops a rare combination of common words
// (cli/stats.go) along with the common ones.
func rareIdents(keys []string, st Stats) []string {
	var out []string
	for _, k := range keys {
		for _, w := range keyWords(k) {
			if isRare(w, st) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

func isRare(w string, st Stats) bool {
	return float64(st.DF[w])/float64(st.Docs) < RareShare
}

// keyWords are the words an identifier key is made of; an issue number's
// is its number.
func keyWords(k string) []string {
	return rankterms.Words(k, len(k))
}

// memoryIdents are the identifier keys in the answer that some cited fact
// holds and none of the asked texts does.
func memoryIdents(answer string, asked, cited []string) []string {
	askedJoined := make([]string, len(asked))
	for i, a := range asked {
		askedJoined[i] = wordStream(a)
	}
	citedJoined := make([]string, len(cited))
	for i, c := range cited {
		citedJoined[i] = wordStream(c)
	}
	var out []string
outer:
	for _, k := range Identifiers(answer) {
		for i, a := range asked {
			if hasKey(a, askedJoined[i], k) {
				continue outer
			}
		}
		for i, c := range cited {
			if hasKey(c, citedJoined[i], k) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// urlRe finds URLs; their key is their words, as for other identifiers.
var urlRe = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s<>"'()\[\]]+`)

// Identifiers returns the identifier keys in text: rankterms'
// identifiers (paths, hashes, issue numbers, snake_case and camelCase
// names) plus URLs and bare numbers of MinNumberDigits or more digits,
// which rankterms leaves out. They are added here so ranking is not
// changed by them.
func Identifiers(text string) []string {
	text = rankterms.Truncate(text, ScanChars)
	seen := map[string]bool{}
	var out []string
	add := func(k string) {
		if k != "" && !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for _, k := range rankterms.Identifiers(text) {
		add(k)
	}
	for _, u := range urlRe.FindAllString(text, -1) {
		u = strings.TrimRight(u, ".,;:!?")
		add(strings.Join(rankterms.Words(u, len(u)), " "))
	}
	for _, w := range rankterms.Words(text, len(text)) {
		if len(w) >= MinNumberDigits && allDigits(w) {
			add(w)
		}
	}
	return out
}

// hasKey reports whether an identifier key occurs in a text: an issue
// number as written, any other key as a contiguous run of the text's
// words. joined is the text's wordStream.
func hasKey(text, joined, k string) bool {
	if strings.HasPrefix(k, "#") {
		for i := 0; ; {
			j := strings.Index(text[i:], k)
			if j < 0 {
				return false
			}
			end := i + j + len(k)
			if end == len(text) || text[end] < '0' || text[end] > '9' {
				return true
			}
			i = end
		}
	}
	return strings.Contains(joined, " "+k+" ")
}

// wordStream is text's words joined by single spaces, padded with one at
// each end so a key matches only whole words.
func wordStream(text string) string {
	return " " + strings.Join(rankterms.Words(text, ScanChars), " ") + " "
}

func allDigits(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// refRe and markerRe match citation markers: ⟦…⟧ references and runs of
// rendered [n] markers with the space before them. They mirror
// qa.StripCitations, which this package cannot import (qa needs the
// store, which calls this package).
var (
	refRe    = regexp.MustCompile(` ?⟦[^⟦⟧\n]{0,40}⟧`)
	markerRe = regexp.MustCompile(`[ \t]*(?:\[\d{1,4}\])+`)
)

// StripCitations removes citation markers from an answer, so their
// numbers do not count as words. A bracketed number glued to a word
// (args[0]) is not a marker and stays.
func StripCitations(s string) string {
	s = refRe.ReplaceAllString(s, "")
	var b strings.Builder
	last := 0
	for _, m := range markerRe.FindAllStringIndex(s, -1) {
		if s[m[0]] == '[' && m[0] > 0 && isWordByte(s[m[0]-1]) {
			continue
		}
		b.WriteString(s[last:m[0]])
		last = m[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
