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
}

type pinnedRules struct {
	Next  int          `json:"next"`
	Rules []pinnedRule `json:"rules"`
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
	droppedRe    = regexp.MustCompile(`(?i)\b(dropped|reversed|retired|no longer applies)\b`)
	idTokenRe    = regexp.MustCompile(`[A-Za-z0-9][A-Za-z0-9_-]*`)
	sectionRe    = regexp.MustCompile(`^[\s*#_]*([A-Z][A-Za-z ]{2,30}?)[*_]*:`)
	statedRuleRe = regexp.MustCompile(`(?i)\b(going forward|from now on|for future work|for all future|in future work)\b`)
)

// rowLabels are the section labels of rows and lessons.
var rowLabels = map[string]bool{
	"recognize": true, "standing rules": true, "what works": true, "what fails": true, "facts": true,
	"decisive differences": true, "procedure": true, "conduct hazards": true,
	"standing preferences": true, "universal lessons": true,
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

func ruleTokens(s string) map[string]bool {
	set := map[string]bool{}
	for _, t := range llm.FilterQueryTokens(s) {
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
	last := map[string]string{}
	for _, e := range h.episodes {
		id := shortSession(e.Session)
		if d := e.First.UTC().Format("2006-01-02"); d > last[id] {
			last[id] = d
		}
	}
	verified := func(s string) []string {
		var out []string
		seen := map[string]bool{}
		for _, t := range idTokenRe.FindAllString(s, -1) {
			if _, ok := last[t]; ok && !seen[t] {
				seen[t] = true
				out = append(out, t)
			}
		}
		return out
	}
	byID := map[int]*pinnedRule{}
	for i := range p.Rules {
		byID[p.Rules[i].ID] = &p.Rules[i]
	}
	addSessions := func(r *pinnedRule, ids []string) {
		for _, id := range ids {
			if !containsString(r.Sessions, id) {
				r.Sessions = append(r.Sessions, id)
			}
		}
		sort.Strings(r.Sessions)
		for _, id := range r.Sessions {
			if last[id] > r.Last {
				r.Last = last[id]
			}
		}
	}
	seen := map[int]bool{}
	for _, item := range sectionItems(text, "standing rules") {
		tags := pinTagRe.FindAllStringSubmatch(item, -1)
		plain := bullet(pinTagRe.ReplaceAllString(item, ""))
		ids := verified(plain)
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
				addSessions(r, ids)
			}
			continue
		}
		if !inferredRe.MatchString(plain) || len(ids) < pinMinSessions {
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
				addSessions(same, ids)
			}
			continue
		}
		p.Next++
		r := pinnedRule{ID: p.Next, Rule: plain}
		addSessions(&r, ids)
		p.Rules = append(p.Rules, r)
		byID[r.ID] = &p.Rules[len(p.Rules)-1]
		seen[r.ID] = true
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
	toks     map[string]bool
}

func (l *lessonPin) line(tag int) string {
	n := fmt.Sprintf("%d sessions", len(l.sessions))
	if l.stated > 0 {
		n = fmt.Sprintf("stated %d times", l.stated)
	}
	return fmt.Sprintf("- %s (G%d) [rows %s; %s; latest %s]", l.text, tag, strings.Join(l.rows, ", "), n, l.last)
}

// lessonPins gathers the rules the lesson layer must carry: every row's
// standing records backed by pinMinSessions or more sessions, and the
// rules people stated for all future work, verbatim. Rules that say the
// same thing on several rows are listed once.
func (m *Maintainer) lessonPins(project string, rows []store.ViewRow) ([]*lessonPin, error) {
	var pins []*lessonPin
	add := func(text, key string, sessions []string, stated int, last string) {
		toks := ruleTokens(text)
		for _, l := range pins {
			if (l.stated > 0) == (stated > 0) && jaccard(toks, l.toks) >= 0.6 {
				if !containsString(l.rows, key) {
					l.rows = append(l.rows, key)
				}
				for _, s := range sessions {
					l.sessions[s] = true
				}
				l.stated += stated
				if last > l.last {
					l.last = last
				}
				return
			}
		}
		l := &lessonPin{text: text, rows: []string{key}, sessions: map[string]bool{}, stated: stated, last: last, toks: toks}
		for _, s := range sessions {
			l.sessions[s] = true
		}
		pins = append(pins, l)
	}
	for _, r := range rows {
		if strings.HasPrefix(r.Key, "lesson:") {
			continue
		}
		p, err := m.pinned(project, r.Key)
		if err != nil {
			return nil, err
		}
		for _, pr := range p.Rules {
			if pr.Status == "" && len(pr.Sessions) >= pinMinSessions {
				add(pr.Rule, r.Key, pr.Sessions, 0, pr.Last)
			}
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
				add(fmt.Sprintf("%s%q", who, oneLine(e.Text)), r.Key, nil, 1, e.Timestamp.UTC().Format("2006-01-02"))
			}
		}
	}
	return pins, nil
}

// lessonPinnedNote shows the lesson layer the rules it must carry.
const lessonPinnedNote = `
PERSISTED RULES: standing rules the rows inferred from %d or more sessions, and rules people stated for all future work. List every one under Standing preferences, each with its tag, like (G1), at the end of its line, with its scope and count; several may share a line when they say the same thing, with all their tags. Drop or reverse one only when a row shows a newer rule from the same people on the same subject that contradicts it, and then say so in its line, with its tag. A rule about another subject or artifact, or one scoped narrower, does not supersede it.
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

// enforceLessonPins puts back every pinned rule the lesson text left
// out, under Standing preferences, and strips the tags.
func enforceLessonPins(text string, pins []*lessonPin) string {
	seen := map[int]bool{}
	for _, t := range lessonTagRe.FindAllStringSubmatch(text, -1) {
		var n int
		fmt.Sscanf(t[1], "%d", &n)
		seen[n] = true
	}
	var missing []string
	for i, l := range pins {
		if !seen[i+1] {
			missing = append(missing, l.line(i+1))
		}
	}
	text = insertInSection(text, "standing preferences", "Standing preferences", missing, []string{"universal lessons"})
	return strings.TrimSpace(lessonTagRe.ReplaceAllString(text, ""))
}
