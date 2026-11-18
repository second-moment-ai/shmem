package qa

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// citationClause asks the synthesis model to cite the numbered records it
// relies on. The markers are parsed back out of the reply (resolveCitations)
// and mapped to fact IDs, so the answer can say which facts it rests on
// rather than every fact it was shown.
const citationClause = `Each record in the context starts with a number in square brackets, like [3]. When a statement in your answer relies on a record, put that record's number right after the statement, like [3], or [2][5] for several. Cite only records you actually used; anything answered from general knowledge needs no citation. Do not add a separate list of sources at the end.`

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
	// Repo is the repository the fact was captured in, when stamped.
	Repo string `json:"repo,omitempty"`
	// From names the teammate a received fact came from; "" for the
	// asker's own facts.
	From string `json:"from,omitempty"`
}

// citationTitleMax is the longest Title, in runes, before truncation.
const citationTitleMax = 80

// repoStampKey is the metadata key holding the repository a fact was
// captured in.
const repoStampKey = "stamp_repo"

// markerRe matches a citation marker: [3], or a grouped [1, 4].
var markerRe = regexp.MustCompile(`\[(\d{1,4}(?:\s*,\s*\d{1,4})*)\]`)

// markerHit is one marker found in prose: its byte span and the record
// numbers it names, in order.
type markerHit struct {
	start, end int
	nums       []int
}

// findMarkers returns the citation markers in s, a run of prose (no code).
// valid reports whether a record number exists. A bracketed number glued
// to a word ("args[0]") is a citation only when every number in it is
// valid, so index expressions in prose are left alone; a markdown link
// label ("[1](url)") never is.
func findMarkers(s string, valid func(int) bool) []markerHit {
	var hits []markerHit
	for _, m := range markerRe.FindAllStringSubmatchIndex(s, -1) {
		start, end := m[0], m[1]
		if end < len(s) && s[end] == '(' {
			continue
		}
		if start > 0 && (s[start-1] == '!' || s[start-1] == '[') {
			continue
		}
		var nums []int
		allValid := true
		for _, part := range strings.Split(s[m[2]:m[3]], ",") {
			n, err := strconv.Atoi(strings.TrimSpace(part))
			if err != nil {
				allValid = false
				continue
			}
			if !valid(n) {
				allValid = false
			}
			nums = append(nums, n)
		}
		if start > 0 && isWordByte(s[start-1]) && !allValid {
			continue
		}
		hits = append(hits, markerHit{start: start, end: end, nums: nums})
	}
	return hits
}

func isWordByte(b byte) bool {
	return b == '_' || b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
}

// mapProse applies f to the parts of s outside markdown code — fenced
// blocks and inline spans, both delimited by backtick runs — and returns
// the result. An unterminated backtick run leaves the rest of s as is.
func mapProse(s string, f func(string) string) string {
	var b strings.Builder
	for len(s) > 0 {
		i := strings.IndexByte(s, '`')
		if i < 0 {
			b.WriteString(f(s))
			break
		}
		b.WriteString(f(s[:i]))
		s = s[i:]
		n := 0
		for n < len(s) && s[n] == '`' {
			n++
		}
		end := strings.Index(s[n:], s[:n])
		if end < 0 {
			b.WriteString(s)
			break
		}
		b.WriteString(s[:n+end+n])
		s = s[n+end+n:]
	}
	return b.String()
}

// rewriteMarkers rewrites the citation markers in s through renum, which
// gives a record number's new number, or 0 to drop it. Grouped markers
// become adjacent ones ([1, 4] → [1][4]), a repeat inside a run is
// dropped, and a marker left with no numbers is removed along with one
// space before it.
func rewriteMarkers(s string, valid func(int) bool, renum func(int) int) string {
	return mapProse(s, func(prose string) string {
		hits := findMarkers(prose, valid)
		if len(hits) == 0 {
			return prose
		}
		var b strings.Builder
		last := 0
		var run []int // numbers emitted in the current run of adjacent markers
		// heldSpace is the space before a run whose markers so far were
		// all dropped: it goes back only if a later marker in the run
		// survives.
		heldSpace := false
		for _, h := range hits {
			between := prose[last:h.start]
			if between != "" {
				run = nil
				heldSpace = false
			}
			var out []int
			for _, n := range h.nums {
				nn := renum(n)
				if nn == 0 || containsInt(run, nn) || containsInt(out, nn) {
					continue
				}
				out = append(out, nn)
			}
			if len(out) == 0 {
				// Drop the marker, and hold back the space that
				// introduced it.
				if strings.HasSuffix(between, " ") && len(run) == 0 {
					between = between[:len(between)-1]
					heldSpace = true
				}
				b.WriteString(between)
				last = h.end
				continue
			}
			b.WriteString(between)
			if heldSpace {
				b.WriteByte(' ')
				heldSpace = false
			}
			for _, n := range out {
				fmt.Fprintf(&b, "[%d]", n)
			}
			run = append(run, out...)
			last = h.end
		}
		b.WriteString(prose[last:])
		return b.String()
	})
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// citationOrder returns the valid record numbers s cites, in order of
// first appearance.
func citationOrder(s string, valid func(int) bool) []int {
	var order []int
	seen := make(map[int]bool)
	mapProse(s, func(prose string) string {
		for _, h := range findMarkers(prose, valid) {
			for _, n := range h.nums {
				if valid(n) && !seen[n] {
					seen[n] = true
					order = append(order, n)
				}
			}
		}
		return prose
	})
	return order
}

// resolveCitations renumbers the citation markers in raw, the model's
// reply, against records, the facts numbered 1..len(records) in the
// prompt. Cited records are renumbered 1..n in order of first appearance
// and markers naming no record are dropped. It returns raw rewritten
// and the cited records in their new order.
func resolveCitations(raw string, records []types.Fact) (string, []types.Fact) {
	valid := func(n int) bool { return n >= 1 && n <= len(records) }
	order := citationOrder(raw, valid)
	newNum := make(map[int]int, len(order))
	cited := make([]types.Fact, 0, len(order))
	for i, n := range order {
		newNum[n] = i + 1
		cited = append(cited, records[n-1])
	}
	return rewriteMarkers(raw, valid, func(n int) int { return newNum[n] }), cited
}

// StripCitations removes citation markers ([3], [1][4], [2, 5]) from an
// answer, along with the space before each, for scorers that compare
// answer text against a reference.
func StripCitations(s string) string {
	anyRecord := func(n int) bool { return n >= 1 }
	return rewriteMarkers(s, anyRecord, func(int) int { return 0 })
}

// buildCitations describes the cited facts, numbered from 1. isAsker and
// names identify the asker and name everyone else; see citationFrom.
func buildCitations(cited []types.Fact, isAsker map[string]bool, names func(string) string) []Citation {
	if len(cited) == 0 {
		return nil
	}
	out := make([]Citation, 0, len(cited))
	for i, f := range cited {
		out = append(out, Citation{
			N:       i + 1,
			FactID:  string(f.ID),
			Title:   citationTitle(f),
			Created: f.Timestamp,
			Project: f.Project,
			Repo:    f.Metadata[repoStampKey],
			From:    citationFrom(f, isAsker, names),
		})
	}
	return out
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

// citationFrom names the teammate a fact was received from, or "" for the
// asker's own. A fact is received when its bytes arrived as a replica of
// someone else's space — a share pushed in or a shared-space sweep (the
// store.ViaKey marker, local trust state a fact can't spoof) — and it
// belongs to someone other than the asker. Own-root pulls are the asker's
// own facts from another machine.
func citationFrom(f types.Fact, isAsker map[string]bool, names func(string) string) string {
	switch f.Metadata[store.ViaKey] {
	case store.ViaWire, store.ViaSweep:
	default:
		return ""
	}
	p := f.Person()
	if p == "" || isAsker[p] {
		return ""
	}
	if names != nil {
		if n := names(p); n != "" {
			return n
		}
	}
	return p
}

// FormatSources renders citations as a Sources block for a text answer:
//
//	Sources
//	  [1] Runner-7 retry storm: capped retries at 3
//	      Sep 2 14:10 · billing · github.com/acme/billing
//	      8f2c1a3b…
//
// The detail line carries the date, project and repo (or "from <name>"
// for a received fact), leaving out what's missing. fullIDs prints whole
// fact IDs, for agents that open them; otherwise a short prefix. Dates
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
		fmt.Fprintf(&b, "  %s%s\n", indent, id)
	}
	return strings.TrimRight(b.String(), "\n")
}
