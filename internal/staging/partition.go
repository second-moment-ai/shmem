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
	"github.com/second-moment-ai/shmem/internal/types"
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

// segment is one labeled piece of a span: where its content sits in
// the span's text, so copies are cut from the original (indentation
// and line breaks intact), and whether it starts a paragraph.
type segment struct {
	start, end int
	para       bool
}

// promptText is the segment's content with whitespace runs collapsed,
// for the partition prompt only.
func (s segment) promptText(src string) string {
	return strings.Join(strings.Fields(src[s.start:s.end]), " ")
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

// textLine is one non-blank line: its trimmed content's position, and
// whether a blank line comes before it.
type textLine struct {
	start, end int
	para       bool
}

func textLines(text string) []textLine {
	var out []textLine
	blank := false
	for pos := 0; pos <= len(text); {
		nl := strings.IndexByte(text[pos:], '\n')
		end := len(text)
		if nl >= 0 {
			end = pos + nl
		}
		line := text[pos:end]
		lead := len(line) - len(strings.TrimLeft(line, " \t\r"))
		trail := len(line) - len(strings.TrimRight(line, " \t\r"))
		if lead == len(line) {
			blank = true
		} else {
			out = append(out, textLine{start: pos + lead, end: end - trail, para: blank && len(out) > 0})
			blank = false
		}
		if nl < 0 {
			break
		}
		pos = end + 1
	}
	return out
}

func splitBy(text, by string) []segment {
	var out []segment
	for _, ln := range textLines(text) {
		switch {
		case by == "paragraph" && len(out) > 0 && !ln.para:
			out[len(out)-1].end = ln.end
		case by == "sentence":
			for i, sent := range splitSentences(text[ln.start:ln.end]) {
				out = append(out, segment{start: ln.start + sent[0], end: ln.start + sent[1], para: ln.para && i == 0})
			}
		default:
			out = append(out, segment{start: ln.start, end: ln.end, para: ln.para})
		}
	}
	return out
}

// splitSentences returns the [start, end) of each sentence in a
// trimmed line, splitting after sentence punctuation (and any closing
// quotes or brackets) followed by a space and a capital, quote,
// bracket, or backtick.
func splitSentences(line string) [][2]int {
	var out [][2]int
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
			out = append(out, [2]int{start, j})
			start = j + 1
			for start < len(line) && line[start] == ' ' {
				start++
			}
			i = start - 1
		}
	}
	return append(out, [2]int{start, len(line)})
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
func partitionSpan(l llm.LLM, src string, segs []segment, rules []Rule, never []neverItem) ([][]string, error) {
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
		if s.para {
			sb.WriteString("\n")
		}
		fmt.Fprintf(&sb, "[%d] %s\n", i+1, s.promptText(src))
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
	// records is the copy fact by fact, with omittedMark where segments
	// were left out (just omittedMark for a fact that was all another
	// target's); sources is each fact's text as partitioned, and facts
	// the facts themselves, in order.
	records, sources []string
	facts            []types.Fact
}

// copyFor builds the copy of src for the sibling whose rule is own:
// segments labeled with own, or with no rule at all, are kept as they
// stand in src, with the whitespace before them; segments labeled only
// with other sibling rules are left out, a run of them as one mark.
// never names the never items protecting this target.
func copyFor(src string, segs []segment, labels [][]string, own string, siblings, never map[string]bool) targetCopy {
	var c targetCopy
	var b strings.Builder
	inGap, prev := false, 0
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
		gap := src[prev:s.start]
		prev = s.end
		if !mine && ruled {
			c.omitted = true
			if !inGap {
				// Keep the line breaks before a left-out run, not the
				// indentation of the line it starts on.
				if nl := strings.LastIndexByte(gap, '\n'); nl >= 0 {
					gap = gap[:nl+1]
				}
				b.WriteString(gap + omittedMark)
				inGap = true
			}
			continue
		}
		inGap = false
		c.neverHit = c.neverHit || hit
		b.WriteString(gap + src[s.start:s.end])
		c.kept += s.end - s.start
	}
	c.text = b.String()
	return c
}

// recordsFor splits a copy of src, as copyFor builds it, back into its
// facts: parts[i] starts at starts[i] in src. Each record keeps its own
// segments, with omittedMark for a run of them left out; a run never
// crosses into the next fact, and a fact left out entirely is just
// omittedMark.
func recordsFor(src string, starts []int, segs []segment, labels [][]string, own string, siblings map[string]bool) []string {
	records := make([]strings.Builder, len(starts))
	part := func(pos int) int {
		k := 0
		for k+1 < len(starts) && starts[k+1] <= pos {
			k++
		}
		return k
	}
	inGap, prev, cur := false, 0, -1
	for i, s := range segs {
		k := part(s.start)
		if k != cur {
			cur, prev, inGap = k, starts[k], false
		}
		mine, ruled := false, false
		for _, l := range labels[i] {
			switch {
			case l == own:
				mine = true
			case siblings[l]:
				ruled = true
			}
		}
		gap := src[prev:s.start]
		prev = s.end
		if !mine && ruled {
			if !inGap {
				if nl := strings.LastIndexByte(gap, '\n'); nl >= 0 {
					gap = gap[:nl+1]
				}
				records[k].WriteString(gap + omittedMark)
				inGap = true
			}
			continue
		}
		inGap = false
		records[k].WriteString(gap + src[s.start:s.end])
	}
	out := make([]string, len(records))
	for i := range records {
		out[i] = strings.TrimSpace(records[i].String())
		if out[i] == "" {
			out[i] = omittedMark
		}
	}
	return out
}

// unshared is c without the facts already shared to its target
// (shared, see unshared): a copy ships each fact it keeps whole under
// its own id, which sharing refuses for a fact the target holds. All of
// c when every fact is.
func (c targetCopy) unshared(shared map[string]string) targetCopy {
	out := c
	out.records, out.sources, out.facts = nil, nil, nil
	for i, f := range c.facts {
		if _, ok := shared[string(f.ID)]; ok {
			continue
		}
		out.records = append(out.records, c.records[i])
		out.sources = append(out.sources, c.sources[i])
		out.facts = append(out.facts, f)
	}
	if len(out.facts) == 0 {
		return c
	}
	return out
}

// ids is the copy's facts' ids, in order.
func (c targetCopy) ids() []string {
	out := make([]string, len(c.facts))
	for i, f := range c.facts {
		out[i] = string(f.ID)
	}
	return out
}

// partitionSiblings partitions the span a group of sibling nominations
// share and returns each one's copy, by target. ok is false when the
// partition failed; the siblings then take their own paths.
func partitionSiblings(l llm.LLM, dbPath string, cfg RulesConfig, group []Nomination, targets []string) (map[string]targetCopy, bool) {
	facts, err := loadFacts(dbPath, group[0].SourceIDs)
	if err != nil || len(facts) == 0 {
		return nil, false
	}
	sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	// Tool calls lose their output here when every sibling's rule
	// collapses it, as each copy would at share time anyway.
	collapse := sharing.Publisher{CollapseTools: true}
	for _, nom := range group {
		collapse.CollapseTools = collapse.CollapseTools && cfg.CollapseTools(nom.Rule, nom.Project)
	}
	var parts []string
	var starts []int
	at := 0
	for _, f := range facts {
		// Blank lines around a fact go; a first line's indentation stays.
		p := strings.TrimRight(strings.TrimLeft(collapse.ShipContent(f), "\r\n"), " \t\r\n")
		parts = append(parts, p)
		starts = append(starts, at)
		at += len(p) + len("\n\n")
	}
	src := strings.Join(parts, "\n\n")
	segs := splitSegments(src)
	if len(segs) == 0 {
		return nil, false
	}

	var sibRules []Rule
	siblings := map[string]bool{}
	nevers := map[string]*neverItem{}
	var neverOrder []string
	for i, nom := range group {
		r := ruleOf(cfg, nom)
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
	labels, err := partitionSpan(l, src, segs, sibRules, never)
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
		c := copyFor(src, segs, labels, nom.Rule, siblings, protects)
		c.records = recordsFor(src, starts, segs, labels, nom.Rule, siblings)
		c.sources, c.facts = parts, facts
		out[targets[i]] = c
	}
	return out, true
}

// ruleOf finds the rule a nomination names among the rules that could
// have produced it (the globals and its own project's), as ModeFor
// does: two projects may each have a rule with the same title.
func ruleOf(cfg RulesConfig, nom Nomination) Rule {
	for _, r := range cfg.RulesFor(nom.Project) {
		if r.Title == nom.Rule {
			return r
		}
	}
	return Rule{Title: nom.Rule}
}

// siblingOmissions tells a narration for own's target to leave out what
// only concerns the other siblings' rules.
func siblingOmissions(cfg RulesConfig, own string, group []Nomination) []string {
	var out []string
	for _, nom := range group {
		if nom.Rule == own {
			continue
		}
		r := ruleOf(cfg, nom)
		out = append(out, fmt.Sprintf("Anything that concerns only %q (%s) and not %q; keep what both need.",
			r.Title, strings.Join(strings.Fields(r.Criteria), " "), own))
	}
	return out
}

// mintCopy mints a target's copy of a partitioned span as a redacted
// span, fact by fact, like a redaction (see mintShareable): a fact the
// copy keeps whole ships as itself, the others as stand-ins holding
// their part of the copy, with [omitted] where the other targets' parts
// were (and alone, for a fact that was all theirs). A copy whose kept
// segments break the target's never rules, that the evaluator named
// parts of to hide, or that is over the raw cap goes through word-level
// redaction first; if that fails, the copy can't ship as text, and the
// caller narrates instead.
func mintCopy(pub sharing.Publisher, l llm.LLM, nom Nomination, cfg RulesConfig, target string, c targetCopy) (minted, error) {
	records := append([]string{}, c.records...)
	total := 0
	for _, r := range records {
		total += len(r)
	}
	if c.neverHit || len(nom.Redact) > 0 || total > maxRawChars {
		hide := append(append([]string{}, nom.Redact...), neverOmissions(cfg, target)...)
		redacted, rerr := distill.RedactRecords(l, records, hide, maxRawChars)
		if rerr == nil {
			redacted, rerr = guardRecords(c.facts, records, redacted, len(hide) > 0)
		}
		if rerr != nil {
			return minted{}, rerr
		}
		records = redacted
	}
	for i := range records {
		records[i] = strings.ReplaceAll(records[i], omittedMark, distill.Omitted)
	}
	ship, err := mintStandIns(pub, c.facts, c.sources, records)
	if err != nil {
		return minted{}, err
	}
	return minted{ShipIDs: ship, Title: nom.Title, Form: FormRedact}, nil
}

// siblingGroups finds the nominations that share a span but aim at
// different targets, and partitions each such span once, on first use.
// A merge's partition of a widened span among an item's siblings goes
// through it too (see partition), so one scan labels each span and set
// of rules once.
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

// scope is the siblings of a nomination of span aimed at target: the
// other targets' rules in its group (see Item.Siblings).
func (g *siblingGroups) scope(cfg RulesConfig, span, target string) []Sibling {
	if target == "" {
		return nil
	}
	var out []Sibling
	for _, n := range g.groups[span] {
		if _, t := cfg.ModeFor(n.Rule, n.Project); t != target {
			out = append(out, Sibling{Rule: n.Rule, Target: t})
		}
	}
	return out
}

// copyFor returns target's copy of the span nom shares with its
// siblings, and the sibling group. ok is false when nom has no
// siblings or the partition failed. span is the evaluated span, before
// any trimming the scan did for this target.
func (g *siblingGroups) copyFor(l llm.LLM, dbPath string, cfg RulesConfig, span string, target string) (targetCopy, []Nomination, bool) {
	group := g.groups[span]
	if group == nil || target == "" {
		return targetCopy{}, nil, false
	}
	targets := make([]string, len(group))
	for i, n := range group {
		_, targets[i] = cfg.ModeFor(n.Rule, n.Project)
	}
	copies, ok := g.partition(l, dbPath, cfg, group, targets)
	if !ok {
		return targetCopy{}, nil, false
	}
	c, ok := copies[target]
	return c, group, ok
}

// partition is partitionSiblings for group (sharing group[0]'s span,
// aimed at targets), remembered by span and rules for the rest of the
// scan, a failure too.
func (g *siblingGroups) partition(l llm.LLM, dbPath string, cfg RulesConfig, group []Nomination, targets []string) (map[string]targetCopy, bool) {
	pairs := make([]string, len(group))
	for i, n := range group {
		pairs[i] = n.Project + "\x00" + n.Rule + "\x00" + targets[i]
	}
	sort.Strings(pairs)
	key := spanHash(group[0].SourceIDs) + "\x00" + strings.Join(pairs, "\x01")
	if g.failed[key] {
		return nil, false
	}
	if copies, ok := g.copies[key]; ok {
		return copies, true
	}
	copies, ok := partitionSiblings(l, dbPath, cfg, group, targets)
	if !ok {
		g.failed[key] = true
		return nil, false
	}
	g.copies[key] = copies
	return copies, true
}
