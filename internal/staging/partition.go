package staging

// Sibling nominations: one moment the evaluator nominated under rules
// aimed at different targets. Each target should get the parts of the
// span its rule covers, not the parts that only concern another
// target. One partition call labels every sentence of the span with
// the sibling rules it belongs to (and the never rules it breaks);
// each target's copy is then built in code from those labels.

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

const (
	// maxPartitionSegments bounds how many pieces the partition call
	// labels. A span with more sentences is labeled by paragraph.
	maxPartitionSegments = 300
	// minCopyChars is the least a target's copy must keep of the span
	// (placeholders aside) to ship as the span's own text. A smaller
	// copy is narrated instead.
	minCopyChars = 60
	// omittedMark stands in for left-out segments while a copy goes
	// through word-level redaction: it is ordinary text to the
	// redaction verifier, and becomes distill.Omitted afterwards.
	omittedMark = "⟦omitted⟧"
)

// partitionPrompt marks a partition call (tests route on it).
const partitionPrompt = "You sort a passage, piece by piece, before it is shared with several audiences."

const partitionPromptTemplate = partitionPrompt + `

Each RULE sends what it covers to one audience. Each NEVER item may not go to the audiences it names.

For each RULE, list the numbers of the SEGMENTS that belong to it; for each NEVER item, the segments that contain it. A segment belongs to a rule when that rule's audience needs it: either it matches the rule, or the rule's matching segments don't make sense without it (a cause, a constraint, what was decided). A segment can belong to several rules. Leave out segments that are neutral (thanks, scheduling, filler) and that no rule needs; anything not listed is neutral. Blank lines between segments mark paragraphs; a whole paragraph often belongs to the same rules, so use ranges.

RULES:
%s
NEVER:
%s
SEGMENTS:
%s
Respond with ONLY a JSON object mapping each title to its segment numbers, as numbers or "first-last" ranges, e.g. {"billing": [1, 2, "5-7"], "eng": [2, "8-12"]}. Keys are the RULE and NEVER titles exactly as written before each colon, never audience names. Omit titles with no segments.`

// segment is one labeled piece of a span: its text and the separator
// that comes before it when the span is put back together.
type segment struct {
	text string
	sep  string
}

// splitSegments splits text (facts joined by blank lines) into
// sentences, falling back to lines and then paragraphs when there are
// more than maxPartitionSegments.
func splitSegments(text string) []segment {
	for _, by := range []string{"sentence", "line", "paragraph"} {
		segs := splitBy(text, by)
		if len(segs) <= maxPartitionSegments || by == "paragraph" {
			return segs
		}
	}
	return nil
}

func splitBy(text, by string) []segment {
	var out []segment
	for pi, para := range strings.Split(strings.TrimSpace(text), "\n\n") {
		para = strings.TrimSpace(para)
		if para == "" {
			continue
		}
		sep := "\n\n"
		if pi == 0 || len(out) == 0 {
			sep = ""
		}
		if by == "paragraph" {
			out = append(out, segment{text: para, sep: sep})
			continue
		}
		for li, line := range strings.Split(para, "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			if li > 0 {
				sep = "\n"
			}
			if by == "line" {
				out = append(out, segment{text: line, sep: sep})
				continue
			}
			for _, s := range splitSentences(line) {
				out = append(out, segment{text: s, sep: sep})
				sep = " "
			}
		}
	}
	return out
}

// splitSentences splits a line after sentence punctuation (and any
// closing quotes or brackets) followed by a space and a capital,
// quote, bracket, or backtick.
func splitSentences(line string) []string {
	var out []string
	start := 0
	for i := 0; i+2 < len(line); i++ {
		if !strings.ContainsRune(".!?", rune(line[i])) {
			continue
		}
		j := i + 1
		for j < len(line) && strings.ContainsRune(`)]"'`, rune(line[j])) {
			j++
		}
		if j+1 >= len(line) || line[j] != ' ' {
			continue
		}
		if c := line[j+1]; (c >= 'A' && c <= 'Z') || strings.ContainsRune("\"'(`[", rune(c)) {
			out = append(out, strings.TrimSpace(line[start:j]))
			start = j + 1
			i = j
		}
	}
	return append(out, strings.TrimSpace(line[start:]))
}

// neverItem is a never rule and the sibling targets it protects.
type neverItem struct {
	rule    Rule
	targets map[string]bool
}

// partitionSpan asks the model which sibling rules and never items
// each segment belongs to. rules are the sibling nominations' rules,
// each with its target. The answer lists segment numbers per title,
// so its length follows the labeled ranges, not the span; anything
// unlisted is neutral. An answer that doesn't parse is an error.
func partitionSpan(l llm.LLM, segs []segment, rules []Rule, never []neverItem) ([][]string, error) {
	var rb, nb, sb strings.Builder
	for _, r := range rules {
		fmt.Fprintf(&rb, "- %s: %s (audience: %s)\n", r.Title, strings.Join(strings.Fields(r.Criteria), " "), r.Target)
	}
	for _, n := range never {
		var ts []string
		for t := range n.targets {
			ts = append(ts, t)
		}
		sort.Strings(ts)
		fmt.Fprintf(&nb, "- %s: %s (audiences: %s)\n", n.rule.Title, strings.Join(strings.Fields(n.rule.Criteria), " "), strings.Join(ts, ", "))
	}
	if nb.Len() == 0 {
		nb.WriteString("(none)\n")
	}
	for i, s := range segs {
		if i > 0 && s.sep == "\n\n" {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "[%d] %s\n", i+1, strings.Join(strings.Fields(s.text), " "))
	}
	out, err := l.Generate(fmt.Sprintf(partitionPromptTemplate, rb.String(), nb.String(), sb.String()))
	if err != nil {
		return nil, fmt.Errorf("partition: %w", err)
	}
	known := map[string]bool{}
	for _, r := range rules {
		known[r.Title] = true
	}
	for _, n := range never {
		known[n.rule.Title] = true
	}
	return parseLabels(out, len(segs), known)
}

// parseLabels reads the partition answer: titles mapped to segment
// numbers and "first-last" ranges. Anything not listed is neutral. It
// is strict, since a misread label routes text to the wrong audience:
// an unknown title, a number out of range, a reversed range, or any
// entry that isn't a number or a range fails the whole answer.
func parseLabels(out string, n int, known map[string]bool) ([][]string, error) {
	start, end := strings.Index(out, "{"), strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return nil, fmt.Errorf("partition: no JSON object in the answer")
	}
	var raw map[string][]json.RawMessage
	if err := json.Unmarshal([]byte(out[start:end+1]), &raw); err != nil {
		return nil, fmt.Errorf("partition: %w", err)
	}
	titles := make([]string, 0, len(raw))
	for t := range raw {
		titles = append(titles, t)
	}
	sort.Strings(titles)
	labels := make([][]string, n)
	for _, title := range titles {
		if !known[title] {
			return nil, fmt.Errorf("partition: unknown title %q", title)
		}
		seen := map[int]bool{}
		for _, entry := range raw[title] {
			first, last, err := parseRange(entry)
			if err != nil {
				return nil, fmt.Errorf("partition: %s: %w", title, err)
			}
			if first < 1 || last > n || first > last {
				return nil, fmt.Errorf("partition: %s: range %d-%d outside 1-%d", title, first, last, n)
			}
			for i := first; i <= last; i++ {
				if !seen[i] {
					seen[i] = true
					labels[i-1] = append(labels[i-1], title)
				}
			}
		}
	}
	return labels, nil
}

// parseRange reads one entry: a number, or a "first-last" string.
func parseRange(entry json.RawMessage) (first, last int, err error) {
	var num int
	if json.Unmarshal(entry, &num) == nil {
		return num, num, nil
	}
	var s string
	if err := json.Unmarshal(entry, &s); err != nil {
		return 0, 0, fmt.Errorf("entry %s is not a number or range", entry)
	}
	a, b, isRange := strings.Cut(strings.TrimSpace(s), "-")
	if first, err = strconv.Atoi(strings.TrimSpace(a)); err != nil {
		return 0, 0, fmt.Errorf("entry %q is not a number or range", s)
	}
	if !isRange {
		return first, first, nil
	}
	if last, err = strconv.Atoi(strings.TrimSpace(b)); err != nil {
		return 0, 0, fmt.Errorf("entry %q is not a number or range", s)
	}
	return first, last, nil
}

// targetCopy is one target's share of a partitioned span.
type targetCopy struct {
	text     string // with omittedMark where segments were left out
	kept     int    // characters of the span's own text kept
	omitted  bool   // some segment belongs only to other targets
	neverHit bool   // a kept segment breaks one of the target's never rules
}

// copyFor builds the copy for the sibling whose rule is own: segments
// labeled with own, or with no rule at all, are kept; segments labeled
// only with other sibling rules are left out, a run of them as one
// mark. never names the never items protecting this target.
func copyFor(segs []segment, labels [][]string, own string, siblings, never map[string]bool) targetCopy {
	var c targetCopy
	var b strings.Builder
	inGap := false
	for i, s := range segs {
		mine, ruled, hit := false, false, false
		for _, l := range labels[i] {
			switch {
			case l == own:
				mine = true
			case siblings[l]:
				ruled = true
			case never[l]:
				hit = true
			}
		}
		if !mine && ruled {
			c.omitted = true
			if !inGap {
				b.WriteString(s.sep + omittedMark)
				inGap = true
			}
			continue
		}
		inGap = false
		c.neverHit = c.neverHit || hit
		b.WriteString(s.sep + s.text)
		c.kept += len(s.text)
	}
	c.text = b.String()
	return c
}

// partitionSiblings partitions the span a group of sibling nominations
// share and returns each one's copy, by target. ok is false when the
// partition failed; the siblings then take their own paths.
func partitionSiblings(l llm.LLM, dbPath string, cfg RulesConfig, rules []Rule, group []Nomination, targets []string) (map[string]targetCopy, bool) {
	facts, err := loadFacts(dbPath, group[0].SourceIDs)
	if err != nil || len(facts) == 0 {
		return nil, false
	}
	sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	var parts []string
	for _, f := range facts {
		parts = append(parts, strings.TrimSpace(f.Content))
	}
	segs := splitSegments(strings.Join(parts, "\n\n"))
	if len(segs) == 0 {
		return nil, false
	}

	var sibRules []Rule
	siblings := map[string]bool{}
	nevers := map[string]*neverItem{}
	var neverOrder []string
	for i, nom := range group {
		r := ruleNamed(rules, nom.Rule)
		r.Target = targets[i]
		sibRules = append(sibRules, r)
		siblings[r.Title] = true
		for _, n := range expandedNever(cfg, targets[i]) {
			item, ok := nevers[n.Title]
			if !ok {
				item = &neverItem{rule: n, targets: map[string]bool{}}
				nevers[n.Title] = item
				neverOrder = append(neverOrder, n.Title)
			}
			item.targets[targets[i]] = true
		}
	}
	var never []neverItem
	for _, t := range neverOrder {
		never = append(never, *nevers[t])
	}
	labels, err := partitionSpan(l, segs, sibRules, never)
	if err != nil {
		return nil, false
	}
	out := map[string]targetCopy{}
	for i, nom := range group {
		protects := map[string]bool{}
		for _, n := range never {
			if n.targets[targets[i]] {
				protects[n.rule.Title] = true
			}
		}
		out[targets[i]] = copyFor(segs, labels, nom.Rule, siblings, protects)
	}
	return out, true
}

// ruleNamed finds a rule by title, or a bare rule with that title.
func ruleNamed(rules []Rule, title string) Rule {
	for _, r := range rules {
		if r.Title == title {
			return r
		}
	}
	return Rule{Title: title}
}

// siblingOmissions tells a narration for own's target to leave out what
// only concerns the other siblings' rules.
func siblingOmissions(rules []Rule, own string, group []Nomination) []string {
	var out []string
	for _, nom := range group {
		if nom.Rule == own {
			continue
		}
		r := ruleNamed(rules, nom.Rule)
		out = append(out, fmt.Sprintf("Anything that concerns only %q (%s) and not %q; keep what both need.",
			r.Title, strings.Join(strings.Fields(r.Criteria), " "), own))
	}
	return out
}

// mintCopy mints a target's copy of a partitioned span as one new fact.
// A copy whose kept segments break the target's never rules, that the
// evaluator named parts of to hide, or that is over the raw cap goes
// through word-level redaction first; if that fails, the copy can't
// ship as text, and the caller narrates instead.
func mintCopy(pub sharing.Publisher, l llm.LLM, nom Nomination, cfg RulesConfig, target string, c targetCopy) (id, title string, err error) {
	text := "# " + nom.Title + "\n\n" + c.text
	if c.neverHit || len(nom.Redact) > 0 || len(text) > maxRawChars {
		hide := append(append([]string{}, nom.Redact...), neverOmissions(cfg, target)...)
		redacted, rerr := distill.Redact(l, text, hide, maxRawChars)
		if rerr != nil {
			return "", "", rerr
		}
		text = redacted
	}
	text = strings.ReplaceAll(text, omittedMark, distill.Omitted)
	title, body := splitMinted(text, nom.Title)
	meta := map[string]string{"distilled_from": strings.Join(nom.SourceIDs, ",")}
	minted, err := pub.MintFact("# "+title+"\n\n"+body, nom.Project, meta)
	return string(minted), title, err
}

// siblingGroups finds the nominations that share a span but aim at
// different targets, and partitions each such span once, on first use.
type siblingGroups struct {
	groups map[string][]Nomination // by span hash
	copies map[string]map[string]targetCopy
	failed map[string]bool
}

func newSiblingGroups(cfg RulesConfig, noms []Nomination) *siblingGroups {
	g := &siblingGroups{groups: map[string][]Nomination{}, copies: map[string]map[string]targetCopy{}, failed: map[string]bool{}}
	byTarget := map[string]map[string]bool{}
	for _, nom := range noms {
		if nom.CrossProject {
			continue
		}
		_, target := cfg.ModeFor(nom.Rule, nom.Project)
		key := spanHash(nom.SourceIDs)
		if target == "" || byTarget[key][target] {
			continue
		}
		if byTarget[key] == nil {
			byTarget[key] = map[string]bool{}
		}
		byTarget[key][target] = true
		g.groups[key] = append(g.groups[key], nom)
	}
	for key, group := range g.groups {
		if len(group) < 2 {
			delete(g.groups, key)
		}
	}
	return g
}

// copyFor returns target's copy of the span nom shares with its
// siblings, and the sibling group. ok is false when nom has no
// siblings, its span changed since the evaluation, or the partition
// failed.
func (g *siblingGroups) copyFor(l llm.LLM, dbPath string, cfg RulesConfig, rules []Rule, span string, nom Nomination, target string) (targetCopy, []Nomination, bool) {
	group := g.groups[span]
	if group == nil || target == "" || spanHash(nom.SourceIDs) != span || g.failed[span] {
		return targetCopy{}, nil, false
	}
	copies, done := g.copies[span]
	if !done {
		targets := make([]string, len(group))
		for i, n := range group {
			_, targets[i] = cfg.ModeFor(n.Rule, n.Project)
		}
		var ok bool
		if copies, ok = partitionSiblings(l, dbPath, cfg, rules, group, targets); !ok {
			g.failed[span] = true
			return targetCopy{}, nil, false
		}
		g.copies[span] = copies
	}
	c, ok := copies[target]
	return c, group, ok
}
