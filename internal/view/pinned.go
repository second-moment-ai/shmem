package view

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
)

// Pinned rules keep inferred standing preferences from washing out of a
// row on a later rewrite. A rule a rewrite marks "inferred" and backs
// with pinMinSessions or more of the row's own sessions, cited by id, is
// persisted as a record; every later rewrite of the row is shown its
// records and must restate each, or say why newer sessions drop or
// reverse it. A record the rewrite leaves out silently is put back in
// its Standing rules. The lesson layer is shown every row's records, and
// the rules people stated for all future work, under the same terms.

// A rule that says which of two conflicting sources wins (one person's
// direct message over a second-hand note) is pinned on the same terms,
// marked inferred or not.

// pinMinSessions is how many of a row's sessions must show an inferred
// rule before it is pinned.
const pinMinSessions = 3

// pinnedStatePrefix names the view_state entry holding a row's records.
const pinnedStatePrefix = "pinned\x1f"

func pinnedStateName(project, key string) string {
	return pinnedStatePrefix + project + "\x1f" + key
}

// pinnedRule is one persisted rule of a row.
type pinnedRule struct {
	ID       int      `json:"id"`
	Rule     string   `json:"rule"`
	Sessions []string `json:"sessions"`
	Last     string   `json:"last,omitempty"`
	// Status is "" while the rule stands, "dropped" once a rewrite said
	// newer sessions contradict it; Note is that rewrite's line.
	Status string `json:"status,omitempty"`
	Note   string `json:"note,omitempty"`
	// Members, on a record the lesson layer pooled across rows, are the
	// rules it pooled, each "<row key>\x1f<rule>".
	Members []string `json:"members,omitempty"`
}

type pinnedRules struct {
	Next  int          `json:"next"`
	Rules []pinnedRule `json:"rules"`
	// Candidates are inferred rules the row backs with too few of its
	// own sessions to pin. They persist, gaining sessions as rewrites
	// cite the same rule again, and the lesson layer pools them across
	// rows: a candidate whose rule enough sessions back, counted over
	// every row that states it, is pinned with the pooled sessions.
	Candidates []pinnedRule `json:"candidates,omitempty"`
}

// maxCandidates caps the candidates a row keeps, newest first.
const maxCandidates = 40

// sessionDates maps each of a row's sessions to its first date.
func sessionDates(h *rowHistory) map[string]string {
	last := map[string]string{}
	if h == nil {
		return last
	}
	for _, e := range h.episodes {
		id := shortSession(e.Session)
		if d := e.First.UTC().Format("2006-01-02"); d > last[id] {
			last[id] = d
		}
	}
	return last
}

// verifiedSessions returns the ids in s that name sessions in dates.
func verifiedSessions(s string, dates map[string]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range idTokenRe.FindAllString(s, -1) {
		if _, ok := dates[t]; ok && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	return out
}

// mergeSessions adds ids to r's sessions and moves its date up to the
// latest of them that dates knows.
func mergeSessions(r *pinnedRule, ids []string, dates map[string]string) {
	for _, id := range ids {
		if !containsString(r.Sessions, id) {
			r.Sessions = append(r.Sessions, id)
		}
	}
	sort.Strings(r.Sessions)
	for _, id := range r.Sessions {
		if dates[id] > r.Last {
			r.Last = dates[id]
		}
	}
}

func (m *Maintainer) pinned(project, key string) (pinnedRules, error) {
	var p pinnedRules
	v, err := m.Store.ViewState(pinnedStateName(project, key))
	if err != nil || strings.TrimSpace(v) == "" {
		return p, err
	}
	err = json.Unmarshal([]byte(v), &p)
	return p, err
}

func (m *Maintainer) setPinned(project, key string, p pinnedRules) error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return m.Store.SetViewState(pinnedStateName(project, key), string(b))
}

// pinnedNote shows a rewrite its row's persisted rules.
const pinnedNote = `
PERSISTED RULES: standing rules earlier rewrites of this row inferred from %d or more sessions. Keep every one under Standing rules, restated with its tag, like (P1), at the end of its line; update its sessions and date from the history. Drop or reverse one only when sessions newer than its latest contradict it, and then say so in its line: "Dropped (P1): <rule>, because <the newer evidence, with session ids and date>" or "Reversed (P1): <the new rule>, because <…>". A rule about another subject, or one scoped narrower, does not contradict it.
%s`

// pinnedBlock lists a row's standing records for its next rewrite.
func pinnedBlock(p pinnedRules) string {
	var b strings.Builder
	for _, r := range p.Rules {
		if r.Status != "" {
			continue
		}
		fmt.Fprintf(&b, "- %s (P%d) [%d sessions: %s; latest %s]\n", r.Rule, r.ID, len(r.Sessions), strings.Join(r.Sessions, ", "), r.Last)
	}
	if b.Len() == 0 {
		return ""
	}
	return fmt.Sprintf(pinnedNote, pinMinSessions, b.String())
}

var (
	pinTagRe     = regexp.MustCompile(`\s*\(P(\d+)\)`)
	lessonTagRe  = regexp.MustCompile(`\s*\(G(\d+)\)`)
	inferredRe   = regexp.MustCompile(`(?i)\binferred\b`)
	droppedRe    = regexp.MustCompile(`(?i)^[^A-Za-z]*(dropped|reversed|retired)\b`)
	idTokenRe    = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_-]*`)
	sectionRe    = regexp.MustCompile(`^[\s*#_]*([A-Z][A-Za-z ]{2,30}?)[*_]*:`)
	statedRuleRe = regexp.MustCompile(`(?i)\b(going forward|from now on|for future work|for all future|in future work)\b`)
)

// rowLabels are the section labels of rows and lessons.
var rowLabels = map[string]bool{
	"recognize": true, "standing rules": true, "what works": true, "what fails": true, "facts": true,
	"decisive differences": true, "procedure": true, "conduct hazards": true,
	"standing preferences": true, "universal lessons": true, "deliverable checks": true,
}

// sectionLabel returns the lowercase label a line opens, or "".
func sectionLabel(line string) string {
	m := sectionRe.FindStringSubmatch(line)
	if m == nil {
		return ""
	}
	l := strings.ToLower(strings.TrimSpace(m[1]))
	if rowLabels[l] {
		return l
	}
	return ""
}

// sectionItems returns the items under a section label: each a top-level
// line with the indented lines under it joined on, and text on the label
// line itself as an item of its own.
func sectionItems(text, label string) []string {
	var items []string
	in := false
	for _, line := range strings.Split(text, "\n") {
		if l := sectionLabel(line); l != "" {
			in = l == label
			if in {
				if _, rest, ok := strings.Cut(line, ":"); ok && strings.TrimSpace(rest) != "" {
					items = append(items, strings.TrimSpace(rest))
				}
			}
			continue
		}
		if !in || strings.TrimSpace(line) == "" {
			continue
		}
		if (strings.HasPrefix(line, " ") || strings.HasPrefix(line, "\t")) && len(items) > 0 {
			items[len(items)-1] += " " + strings.TrimSpace(line)
			continue
		}
		items = append(items, strings.TrimSpace(line))
	}
	return items
}

// insertInSection adds lines at the end of a section, opening it before
// the first later section when the text has none.
func insertInSection(text, label, title string, add []string, before []string) string {
	if len(add) == 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	at := -1
	for i, line := range lines {
		if sectionLabel(line) != label {
			continue
		}
		at = len(lines)
		for j := i + 1; j < len(lines); j++ {
			if sectionLabel(lines[j]) != "" {
				at = j
				break
			}
		}
		for at > i+1 && strings.TrimSpace(lines[at-1]) == "" {
			at--
		}
		break
	}
	if at < 0 {
		block := append([]string{title + ":"}, add...)
		for i, line := range lines {
			for _, b := range before {
				if sectionLabel(line) == b {
					out := append(append(append([]string{}, lines[:i]...), block...), lines[i:]...)
					return strings.Join(out, "\n")
				}
			}
		}
		return strings.TrimRight(text, "\n") + "\n\n" + strings.Join(block, "\n")
	}
	out := append(append(append([]string{}, lines[:at]...), add...), lines[at:]...)
	return strings.Join(out, "\n")
}

// citationRe matches the bracketed scope, counts and session ids a rule
// line cites, which say nothing about what the rule requires.
var citationRe = regexp.MustCompile(`\[[^\]]*\]|\([^)]*\b[a-z]+[0-9-]*[0-9][^)]*\)|(?i)\binferred\b`)

// ruleTokens returns the stemmed words of a rule, without its citations.
func ruleTokens(s string) map[string]bool {
	set := map[string]bool{}
	for _, t := range llm.FilterQueryTokens(citationRe.ReplaceAllString(s, " ")) {
		set[llm.Stem(t)] = true
	}
	return set
}

func bullet(s string) string {
	return strings.TrimSpace(strings.TrimLeft(strings.TrimSpace(s), "-*• "))
}

// pinRules reads a row's fresh rewrite against its records: it updates
// the records the rewrite restates, retires those it says newer sessions
// drop or reverse, pins inferred rules backed by enough of the row's
// sessions, and puts back any record the rewrite left out. It returns
// the text to store, without tags.
func (m *Maintainer) pinRules(h *rowHistory, p *pinnedRules, text string) string {
	last := sessionDates(h)
	byID := map[int]*pinnedRule{}
	for i := range p.Rules {
		byID[p.Rules[i].ID] = &p.Rules[i]
	}
	seen := map[int]bool{}
	for _, item := range sectionItems(text, "standing rules") {
		tags := pinTagRe.FindAllStringSubmatch(item, -1)
		plain := bullet(pinTagRe.ReplaceAllString(item, ""))
		ids := verifiedSessions(plain, last)
		if len(tags) > 0 {
			for _, t := range tags {
				var n int
				fmt.Sscanf(t[1], "%d", &n)
				r := byID[n]
				if r == nil {
					continue
				}
				seen[n] = true
				if droppedRe.MatchString(plain) {
					r.Status, r.Note = "dropped", plain
					continue
				}
				mergeSessions(r, ids, last)
			}
			continue
		}
		if !pinEligible(plain) || len(ids) == 0 {
			continue
		}
		toks := ruleTokens(plain)
		var same *pinnedRule
		for i := range p.Rules {
			if jaccard(toks, ruleTokens(p.Rules[i].Rule)) >= 0.6 {
				same = &p.Rules[i]
				break
			}
		}
		if same != nil {
			seen[same.ID] = true
			if same.Status == "" {
				mergeSessions(same, ids, last)
			}
			continue
		}
		// Too few sessions on this rewrite alone: a candidate, which
		// earlier rewrites citing the same rule may already back.
		c := pinnedRule{Rule: plain}
		for i := range p.Candidates {
			if jaccard(toks, ruleTokens(p.Candidates[i].Rule)) >= 0.6 {
				c = p.Candidates[i]
				c.Rule = plain
				p.Candidates = append(p.Candidates[:i], p.Candidates[i+1:]...)
				break
			}
		}
		mergeSessions(&c, ids, last)
		if len(c.Sessions) < pinMinSessions {
			p.Candidates = append(p.Candidates, c)
			continue
		}
		p.Next++
		c.ID = p.Next
		p.Rules = append(p.Rules, c)
		byID[c.ID] = &p.Rules[len(p.Rules)-1]
		seen[c.ID] = true
	}
	if len(p.Candidates) > maxCandidates {
		sort.SliceStable(p.Candidates, func(i, j int) bool { return p.Candidates[i].Last > p.Candidates[j].Last })
		p.Candidates = p.Candidates[:maxCandidates]
	}
	var missing []string
	for _, r := range p.Rules {
		if r.Status == "" && !seen[r.ID] {
			missing = append(missing, "- "+r.Rule)
		}
	}
	text = insertInSection(text, "standing rules", "Standing rules", missing, []string{"what works", "what fails", "facts"})
	return strings.TrimSpace(pinTagRe.ReplaceAllString(text, ""))
}

func containsString(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// lessonPin is a rule the lesson layer must carry.
type lessonPin struct {
	text     string
	rows     []string
	sessions map[string]bool
	stated   int
	last     string
}

func (l *lessonPin) scope() string {
	where := strings.Join(l.rows, ", ")
	if len(l.rows) > 3 {
		where = fmt.Sprintf("%d rows", len(l.rows))
	}
	n := fmt.Sprintf("%d sessions", len(l.sessions))
	if l.stated > 0 {
		n = fmt.Sprintf("stated %d times", l.stated)
	}
	return fmt.Sprintf("[%s; %s; latest %s]", where, n, l.last)
}

func (l *lessonPin) line(tag int) string {
	return fmt.Sprintf("- %s (G%d) %s", l.text, tag, l.scope())
}

// poolItem is one rule offered to the lesson layer: a row's pinned
// record or candidate, or a rule someone stated for all future work.
type poolItem struct {
	text     string
	row      string
	sessions []string
	stated   int
	last     string
	pinned   bool        // a row's record, already backed by enough sessions
	pool     *pinnedRule // a record pooled by an earlier lesson write
	toks     map[string]bool
}

// lessonPins gathers the rules the lesson layer must carry. It offers
// every row's pinned records, its candidates (stored, and inferred
// rules its current text cites sessions for), the rules people stated
// for all future work, and the records earlier lesson writes pooled;
// merges near-duplicates across rows, first by wording and then with
// one grouping call, summing their distinct sessions; and keeps each
// merged rule that is stated or that enough sessions back. A rule
// pooled from several rules is persisted with its sessions and members
// at the lesson row, so that later writes keep it.
func (m *Maintainer) lessonPins(project string, rows []store.ViewRow, hs map[[2]string]*rowHistory) ([]*lessonPin, error) {
	var items []*poolItem
	add := func(it *poolItem) {
		it.toks = ruleTokens(it.text)
		items = append(items, it)
	}
	pooled, err := m.pinned(project, lessonKey)
	if err != nil {
		return nil, err
	}
	for i := range pooled.Rules {
		r := &pooled.Rules[i]
		add(&poolItem{text: r.Rule, row: lessonKey, sessions: r.Sessions, last: r.Last, pinned: true, pool: r})
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "lesson:") {
			continue
		}
		p, err := m.pinned(project, r.Key)
		if err != nil {
			return nil, err
		}
		var known []map[string]bool
		for _, pr := range p.Rules {
			if pr.Status == "" && len(pr.Sessions) >= pinMinSessions {
				add(&poolItem{text: pr.Rule, row: r.Key, sessions: pr.Sessions, last: pr.Last, pinned: true})
			}
			known = append(known, ruleTokens(pr.Rule))
		}
		isKnown := func(toks map[string]bool) bool {
			for _, k := range known {
				if jaccard(toks, k) >= 0.6 {
					return true
				}
			}
			return false
		}
		for _, c := range p.Candidates {
			add(&poolItem{text: c.Rule, row: r.Key, sessions: c.Sessions, last: c.Last})
			known = append(known, ruleTokens(c.Rule))
		}
		dates := sessionDates(hs[[2]string{project, r.Key}])
		for _, item := range sectionItems(r.Summary, "standing rules") {
			plain := bullet(item)
			if !pinEligible(plain) || droppedRe.MatchString(plain) {
				continue
			}
			ids := verifiedSessions(plain, dates)
			if len(ids) == 0 || isKnown(ruleTokens(plain)) {
				continue
			}
			c := pinnedRule{Rule: plain}
			mergeSessions(&c, ids, dates)
			add(&poolItem{text: plain, row: r.Key, sessions: c.Sessions, last: c.Last})
			known = append(known, ruleTokens(plain))
		}
		for _, e := range r.Exceptions {
			if m.replayUntil > 0 && e.Timestamp.Unix() > m.replayUntil {
				continue
			}
			if statedRuleRe.MatchString(e.Text) {
				who := ""
				if e.Who != "" {
					who = e.Who + ": "
				}
				add(&poolItem{text: fmt.Sprintf("%s%q", who, oneLine(e.Text)), row: r.Key, stated: 1, last: e.Timestamp.UTC().Format("2006-01-02")})
			}
		}
	}
	groups, wording := m.poolGroups(items)
	var pins []*lessonPin
	var keep pinnedRules
	for gi, g := range groups {
		l := &lessonPin{sessions: map[string]bool{}}
		var best, quote *poolItem
		var members []string
		for _, it := range g {
			if it.pool != nil {
				for _, mb := range it.pool.Members {
					if !containsString(members, mb) {
						members = append(members, mb)
					}
					if row, _, _ := strings.Cut(mb, "\x1f"); !containsString(l.rows, row) {
						l.rows = append(l.rows, row)
					}
				}
			} else {
				if mb := it.row + "\x1f" + it.text; !containsString(members, mb) {
					members = append(members, mb)
				}
				if !containsString(l.rows, it.row) {
					l.rows = append(l.rows, it.row)
				}
			}
			for _, s := range it.sessions {
				l.sessions[s] = true
			}
			l.stated += it.stated
			if it.last > l.last {
				l.last = it.last
			}
			if it.stated > 0 && (quote == nil || it.last > quote.last) {
				quote = it
			}
			if best == nil || len(it.sessions) > len(best.sessions) {
				best = it
			}
		}
		if l.stated == 0 && len(l.sessions) < pinMinSessions {
			continue
		}
		switch {
		case quote != nil:
			l.text = quote.text
		case len(g) > 1 && wording[gi] != "":
			l.text = wording[gi]
		default:
			l.text = best.text
		}
		pins = append(pins, l)
		if l.stated > 0 || len(members) < 2 {
			continue
		}
		r := pinnedRule{ID: len(keep.Rules) + 1, Rule: l.text, Last: l.last, Members: members}
		for s := range l.sessions {
			r.Sessions = append(r.Sessions, s)
		}
		sort.Strings(r.Sessions)
		keep.Rules = append(keep.Rules, r)
	}
	keep.Next = len(keep.Rules)
	all := len(pins)
	if len(pins) > lessonPinsMax {
		// The lesson layer is for what crosses rows: stated rules first,
		// then rules pooled from the most rows, then the best backed. A
		// rule cut here stays pinned on its own row.
		sort.SliceStable(pins, func(i, j int) bool {
			a, b := pins[i], pins[j]
			if (a.stated > 0) != (b.stated > 0) {
				return a.stated > 0
			}
			if len(a.rows) != len(b.rows) {
				return len(a.rows) > len(b.rows)
			}
			return len(a.sessions) > len(b.sessions)
		})
		pins = pins[:lessonPinsMax]
	}
	m.Opt.Log("view: pooled %d rules into %d groups; %d persisted (%d offered), %d pooled across rows", len(items), len(groups), all, len(pins), len(keep.Rules))
	if err := m.setPinned(project, lessonKey, keep); err != nil {
		return nil, err
	}
	return pins, nil
}

// poolGroups partitions items into rules that say the same thing: those
// worded alike (or, inferred, backed by the same sessions) merge
// directly, and one grouping call merges paraphrases across the rest.
// It returns the groups and, per group, the call's wording, if any.
func (m *Maintainer) poolGroups(items []*poolItem) ([][]*poolItem, []string) {
	parent := make([]int, len(items))
	for i := range parent {
		parent[i] = i
	}
	var find func(int) int
	find = func(i int) int {
		for parent[i] != i {
			parent[i] = parent[parent[i]]
			i = parent[i]
		}
		return i
	}
	union := func(a, b int) { parent[find(a)] = find(b) }
	for i := range items {
		for j := 0; j < i; j++ {
			a, b := items[i], items[j]
			if (a.stated > 0) != (b.stated > 0) {
				continue
			}
			if pooledMember(a, b) || pooledMember(b, a) {
				union(i, j)
				continue
			}
			if jaccard(a.toks, b.toks) >= 0.6 || (a.stated == 0 && len(a.sessions) >= pinMinSessions && strings.Join(a.sessions, ",") == strings.Join(b.sessions, ",")) {
				union(i, j)
			}
		}
	}
	roots := func() []int {
		var rs []int
		for i := range items {
			if find(i) == i {
				rs = append(rs, i)
			}
		}
		return rs
	}
	words := map[int]string{}
	if rs := roots(); len(rs) > 1 && m.LLM != nil && m.LLM.CanGenerate() {
		var b strings.Builder
		for n, r := range rs {
			kind := "inferred"
			if items[r].stated > 0 {
				kind = "stated"
			}
			fmt.Fprintf(&b, "%d [%s; %s] %s\n", n+1, items[r].row, kind, oneLine(items[r].text))
		}
		c, err := llm.CompleteOrGenerate(m.LLM, fmt.Sprintf(poolPrompt, b.String()))
		var reply struct {
			Groups []struct {
				IDs  []int  `json:"ids"`
				Rule string `json:"rule"`
			} `json:"groups"`
		}
		if err == nil && !c.Truncated {
			err = json.Unmarshal([]byte(jsonObject(c.Text)), &reply)
		}
		if err != nil {
			m.Opt.Log("view: rule pooling call skipped: %v", err)
		}
		for _, g := range reply.Groups {
			var members []int
			for _, id := range g.IDs {
				if id >= 1 && id <= len(rs) && !containsInt(members, rs[id-1]) {
					members = append(members, rs[id-1])
				}
			}
			for _, x := range members[min(1, len(members)):] {
				union(x, members[0])
			}
			if len(members) > 1 {
				words[members[0]] = strings.TrimSpace(g.Rule)
			}
		}
	}
	var groups [][]*poolItem
	var wording []string
	at := map[int]int{}
	for i, it := range items {
		r := find(i)
		gi, ok := at[r]
		if !ok {
			gi = len(groups)
			at[r] = gi
			groups = append(groups, nil)
			wording = append(wording, "")
		}
		groups[gi] = append(groups[gi], it)
	}
	for x, w := range words {
		if w != "" {
			wording[at[find(x)]] = w
		}
	}
	return groups, wording
}

// pooledMember reports whether b is one of the rules an earlier lesson
// write pooled into a, as worded then or close to it.
func pooledMember(a, b *poolItem) bool {
	if a.pool == nil || b.pool != nil {
		return false
	}
	for _, mb := range a.pool.Members {
		row, text, _ := strings.Cut(mb, "\x1f")
		if row == b.row && (text == b.text || jaccard(ruleTokens(text), b.toks) >= 0.6) {
			return true
		}
	}
	return false
}

func containsInt(xs []int, x int) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// poolPrompt asks which standing rules say the same thing.
const poolPrompt = `Below are standing rules from the rows of a memory view, each with a number, the row it came from, and whether a person stated it or a row inferred it from corrections. Find the rules that state the same standing rule in different words, within or across rows: following one would satisfy the other for the same kind of work (e.g. "docs for new CLI flags get a copy-paste example" and "new public APIs get a runnable doc example").

Do not group rules that conflict, that differ in what they require, or that are about different subjects, artifacts or steps; sharing a word, a project or a setting is not enough. A rule about one project's specific names or values groups only with the same rule.

For each group of two or more, give its numbers and one wording of the shared rule, at the broadest scope every member supports, in at most 20 words.

RULES:
%s
Reply with JSON only: {"groups":[{"ids":[1,7],"rule":"..."}]}`

// lessonPinnedNote shows the lesson layer the rules it must carry.
const lessonPinnedNote = `
PERSISTED RULES: standing rules the rows inferred from %d or more sessions, pooled across rows, and rules people stated for all future work, each listed once. List every one under Standing preferences, each with its tag, like (G1), at the end of its line, in at most 20 words with a short scope and count; group the rules of one row, person or organization together. Do not restate a persisted rule elsewhere. Drop or reverse one only when a row shows a newer rule from the same people on the same subject that contradicts it, and then say so in its line, with its tag. A rule about another subject or artifact, or one scoped narrower, does not supersede it.
%s`

func lessonPinsBlock(pins []*lessonPin) string {
	if len(pins) == 0 {
		return ""
	}
	var b strings.Builder
	for i, l := range pins {
		b.WriteString(l.line(i+1) + "\n")
	}
	return fmt.Sprintf(lessonPinnedNote, pinMinSessions, b.String())
}

// lessonPinsMax caps the persisted rules the lesson layer must carry,
// so that rules pinned on single rows do not crowd it.
const lessonPinsMax = 36

// lessonPinWords is the room the lesson layer gets per pinned rule, up
// to lessonPinWordsMax in all.
const (
	lessonPinWords    = 6
	lessonPinWordsMax = 360
)

// enforceLessonPins puts back every pinned rule the lesson text left
// out, at the head of Standing preferences, ahead of any sub-heading,
// and strips the tags. A rule the text restates without its tag, in
// its own words, counts as kept. It also returns how many it put back.
func enforceLessonPins(text string, pins []*lessonPin) (string, int) {
	seen := map[int]bool{}
	for _, t := range lessonTagRe.FindAllStringSubmatch(text, -1) {
		var n int
		fmt.Sscanf(t[1], "%d", &n)
		seen[n] = true
	}
	var lineToks []map[string]bool
	for _, line := range strings.Split(text, "\n") {
		if strings.TrimSpace(line) != "" {
			lineToks = append(lineToks, ruleTokens(line))
		}
	}
	var missing []string
	for i, l := range pins {
		if seen[i+1] || restated(ruleTokens(l.text), lineToks) {
			continue
		}
		missing = append(missing, fmt.Sprintf("- %s %s", l.text, l.scope()))
	}
	text = insertAtSectionHead(text, "standing preferences", "Standing preferences", missing)
	return strings.TrimSpace(lessonTagRe.ReplaceAllString(text, "")), len(missing)
}

// restated reports whether some line holds most of a rule's words.
func restated(rule map[string]bool, lines []map[string]bool) bool {
	if len(rule) < 3 {
		return false
	}
	for _, line := range lines {
		n := 0
		for t := range rule {
			if line[t] {
				n++
			}
		}
		if float64(n) >= 0.8*float64(len(rule)) {
			return true
		}
	}
	return false
}

// insertAtSectionHead adds lines right under a section's label, ahead
// of any sub-heading in it, opening the section at the top when the
// text has none.
func insertAtSectionHead(text, label, title string, add []string) string {
	if len(add) == 0 {
		return text
	}
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if sectionLabel(line) != label {
			continue
		}
		out := append(append(append([]string{}, lines[:i+1]...), add...), lines[i+1:]...)
		return strings.Join(out, "\n")
	}
	return title + ":\n" + strings.Join(add, "\n") + "\n\n" + strings.TrimLeft(text, "\n")
}
