package qa

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Record references. Each record in a cited prompt is labeled ⟦n⟧, and the
// model cites records by copying those labels. The brackets don't occur in
// ordinary prose, code, or markdown, so everything in a reply that looks
// like a reference is one, and nothing else is mistaken for one.
const (
	refOpen  = "⟦"
	refClose = "⟧"
)

// recordRef is record n's label in a cited prompt.
func recordRef(n int) string { return refOpen + strconv.Itoa(n) + refClose }

// citationClause asks the synthesis model to cite the records it relies
// on. The references are parsed back out of the reply (resolveCitations)
// and mapped to fact IDs, so the answer can say which facts it rests on
// rather than every fact it was shown.
const citationClause = `Each record in the context starts with a reference like ⟦3⟧. When a statement in your answer relies on a record, put that record's reference right after the statement, copied exactly — ⟦3⟧, or ⟦2⟧⟦5⟧ for several. Cite only records you actually used; anything answered from general knowledge needs no reference. Do not add a separate list of sources at the end.`

// stampClause tells the model what an own fact's stamp line (stampLine)
// is for. Without it the model retells provenance nobody asked about
// ("recorded on a laptop"); with it, a question about where work happened
// still gets answered from the line.
const stampClause = `Some records have their capture provenance after the time — repository and branch, machine, app project. Use it to tell records apart and to answer questions about where or in what something happened; otherwise do not repeat it in your answer.`

// Citation is one fact an answer cites, numbered as the answer's markers
// number it.
type Citation struct {
	// N is the marker number in the answer: [N]. Citations are numbered
	// 1..n in order of first appearance.
	N      int    `json:"n"`
	FactID string `json:"fact_id"`
	// Title is a short label: the fact's title metadata, else its first
	// non-empty line, truncated.
	Title   string    `json:"title"`
	Created time.Time `json:"created"`
	Project string    `json:"project,omitempty"`
	// Repo is the repository the fact was captured in, for the asker's
	// own stamped facts only.
	Repo string `json:"repo,omitempty"`
	// From names the teammate a fact came from; "" for the asker's own.
	From string `json:"from,omitempty"`
	// URL is the fact's permalink on a dashboard that can show it, set
	// by callers that know of one; "" otherwise.
	URL string `json:"url,omitempty"`
}

// citationTitleMax is the longest Title, in runes, before truncation.
const citationTitleMax = 80

// refRe matches a reference as models write it: ⟦3⟧, and the grouped
// variants ⟦3,5⟧, ⟦3, 5⟧ and ⟦3; 5⟧, with stray spaces inside the
// brackets tolerated.
var refRe = regexp.MustCompile(`⟦\s*(\d{1,4}(?:\s*[,;]\s*\d{1,4})*)\s*⟧`)

// strayRefRe matches anything bracketed as a reference, valid or not.
var strayRefRe = regexp.MustCompile(` ?⟦[^⟦⟧\n]{0,40}⟧`)

// renumberRefs rewrites the references in s through renum, which gives a
// record number's new number, or 0 to drop it. Grouped references become
// adjacent ones (⟦1,4⟧ → ⟦1⟧⟦4⟧), a repeat inside a run of adjacent
// references is dropped, and a reference left with no numbers is removed
// along with the space before it.
func renumberRefs(s string, renum func(int) int) string {
	hits := refRe.FindAllStringSubmatchIndex(s, -1)
	if len(hits) == 0 {
		return s
	}
	var b strings.Builder
	last := 0
	var run []int // numbers emitted in the current run of adjacent references
	// heldSpace is the space before a run whose references so far were all
	// dropped: it goes back only if a later reference in the run survives.
	heldSpace := false
	for _, h := range hits {
		between := s[last:h[0]]
		if between != "" {
			run = nil
			heldSpace = false
		}
		var out []int
		for _, part := range strings.FieldsFunc(s[h[2]:h[3]], func(r rune) bool { return r == ',' || r == ';' }) {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				continue
			}
			nn := renum(n)
			if nn == 0 || containsInt(run, nn) || containsInt(out, nn) {
				continue
			}
			out = append(out, nn)
		}
		if len(out) == 0 {
			if strings.HasSuffix(between, " ") && len(run) == 0 {
				between = between[:len(between)-1]
				heldSpace = true
			}
			b.WriteString(between)
			last = h[1]
			continue
		}
		b.WriteString(between)
		if heldSpace {
			b.WriteByte(' ')
			heldSpace = false
		}
		for _, n := range out {
			b.WriteString(recordRef(n))
		}
		run = append(run, out...)
		last = h[1]
	}
	b.WriteString(s[last:])
	return b.String()
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// refOrder returns the record numbers s references that pass valid, in
// order of first appearance.
func refOrder(s string, valid func(int) bool) []int {
	var order []int
	seen := make(map[int]bool)
	for _, m := range refRe.FindAllStringSubmatch(s, -1) {
		for _, part := range strings.FieldsFunc(m[1], func(r rune) bool { return r == ',' || r == ';' }) {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err == nil && valid(n) && !seen[n] {
				seen[n] = true
				order = append(order, n)
			}
		}
	}
	return order
}

// resolveCitations renumbers the references in raw, the model's reply,
// against records, the facts referenced ⟦1⟧..⟦len(records)⟧ in the prompt.
// Cited records are renumbered 1..n in order of first appearance and
// references naming no record are dropped. It returns raw with the
// references rewritten, still in ⟦n⟧ form (see RenderCitations), and the
// cited records in their new order.
func resolveCitations(raw string, records []types.Fact) (string, []types.Fact) {
	valid := func(n int) bool { return n >= 1 && n <= len(records) }
	order := refOrder(raw, valid)
	newNum := make(map[int]int, len(order))
	cited := make([]types.Fact, 0, len(order))
	for i, n := range order {
		newNum[n] = i + 1
		cited = append(cited, records[n-1])
	}
	return renumberRefs(raw, func(n int) int { return newNum[n] }), cited
}

// RenderCitations turns resolved ⟦n⟧ references into the [n] markers
// shown to readers.
func RenderCitations(s string) string {
	return refRe.ReplaceAllStringFunc(s, func(m string) string {
		return "[" + strings.TrimSpace(strings.TrimSuffix(strings.TrimPrefix(m, refOpen), refClose)) + "]"
	})
}

// citationMarkerRe matches a run of rendered [n] markers and the spaces
// before it.
var citationMarkerRe = regexp.MustCompile(`[ \t]*(?:\[\d{1,4}\])+`)

// StripCitations removes citations from an answer — rendered [n] markers
// and any ⟦…⟧ references left in it — along with the space before each,
// for scorers that compare answer text against a reference. A bracketed
// number glued to a word (args[0]) is not a marker and stays.
func StripCitations(s string) string {
	s = strayRefRe.ReplaceAllString(s, "")
	var b strings.Builder
	last := 0
	for _, m := range citationMarkerRe.FindAllStringIndex(s, -1) {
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

// buildCitations describes the cited facts, numbered from 1.
func buildCitations(cited []types.Fact, own ownership, names func(string) string) []Citation {
	if len(cited) == 0 {
		return nil
	}
	out := make([]Citation, 0, len(cited))
	for i, f := range cited {
		c := DescribeFact(f, i+1)
		if own.foreign(f) {
			c.From, c.Repo = own.name(f, names), ""
		}
		out = append(out, c)
	}
	return out
}

// DescribeFact describes one of the asker's own facts as citation n: its
// title, when it was written, its project, and the repository it was
// captured in. Other surfaces that list facts (a share's sources) use it
// so they read like an answer's Sources.
func DescribeFact(f types.Fact, n int) Citation {
	return Citation{
		N:       n,
		FactID:  string(f.ID),
		Title:   citationTitle(f),
		Created: f.Timestamp,
		Project: f.Project,
		Repo:    f.Metadata[types.StampRepo],
	}
}

// citationTitle is a fact's short label: its title metadata, else its
// first non-empty line with any markdown heading marks removed.
func citationTitle(f types.Fact) string {
	for _, k := range []string{"title", "subject_title"} {
		if v := strings.TrimSpace(f.Metadata[k]); v != "" {
			return truncateRunes(v, citationTitleMax)
		}
	}
	for _, line := range strings.Split(f.Content, "\n") {
		line = strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(line), "#"))
		if line != "" {
			return truncateRunes(line, citationTitleMax)
		}
	}
	return ""
}

func truncateRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return strings.TrimSpace(string(r[:n-1])) + "…"
}

// FormatSources renders citations as a Sources block for a text answer:
//
//	Sources
//	  [1] Runner-7 retry storm: capped retries at 3
//	      Sep 2 14:10 · billing · github.com/acme/billing
//	      8f2c1a3b…
//
// The detail line carries the date, project and repo (or "from <name>"
// for a teammate's fact), leaving out what's missing. The last line is the
// fact's permalink when it has one; otherwise its ID, whole when fullIDs
// (for agents that open them), else a short prefix. Dates
// show the year when it isn't now's. Returns "" for no citations.
func FormatSources(cites []Citation, now time.Time, fullIDs bool) string {
	if len(cites) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("Sources\n")
	for _, c := range cites {
		label := fmt.Sprintf("[%d]", c.N)
		indent := strings.Repeat(" ", len(label)+1)
		if c.Title != "" {
			fmt.Fprintf(&b, "  %s %s\n", label, c.Title)
		} else {
			fmt.Fprintf(&b, "  %s\n", label)
		}
		var detail []string
		if !c.Created.IsZero() {
			t := c.Created.Local()
			layout := "Jan 2 15:04"
			if t.Year() != now.Local().Year() {
				layout = "Jan 2 2006 15:04"
			}
			detail = append(detail, t.Format(layout))
		}
		if c.Project != "" && c.Project != "default" {
			detail = append(detail, c.Project)
		}
		if c.From != "" {
			detail = append(detail, "from "+c.From)
		} else if c.Repo != "" {
			detail = append(detail, c.Repo)
		}
		if len(detail) > 0 {
			fmt.Fprintf(&b, "  %s%s\n", indent, strings.Join(detail, " · "))
		}
		id := c.FactID
		if !fullIDs && len(id) > 8 {
			id = id[:8] + "…"
		}
		if c.URL != "" {
			id = c.URL
		}
		fmt.Fprintf(&b, "  %s%s\n", indent, id)
	}
	return strings.TrimRight(b.String(), "\n")
}
