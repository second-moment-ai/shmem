package staging

// The share check: before a share-mode rule ships a nomination, a
// second model call reads what would ship against the target's
// never-rules. A flagged draft is redrafted once, told what the check
// objected to; if the redraft is still flagged (or says nothing), the
// nomination is held as a draft with the objection and, when the check
// thinks another rule fits better, a suggested target. Nothing is moved
// to another target on its own.

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Signals is the share check's verdict on one draft.
type Signals struct {
	// Rule is the rule the check would have used for the raw facts, or
	// "none" when it thinks they shouldn't be shared at all.
	Rule string `json:"rule,omitempty"`
	// Leaks lists never-rules the DRAFT text breaks.
	Leaks []string `json:"leaks,omitempty"`
	// Records are the [n] numbers of the draft's records (a raw or
	// redacted span's facts, a narration's lines) that break them, when
	// the check could point to them.
	Records    []int   `json:"records,omitempty"`
	Confidence float64 `json:"confidence"`
	Reason     string  `json:"reason,omitempty"`
	// Judged is false when the check failed or its answer didn't parse.
	Judged bool `json:"judged"`
}

// Clean reports a judged draft with no leaks.
func (s Signals) Clean() bool { return s.Judged && len(s.Leaks) == 0 }

const checkPromptTemplate = `You audit a draft memory before it is shared. %s aimed at %q under the rule %q.

RULES (each sends a memory to one target):
%s
NEVER (the draft text must not contain any of this):
%s%s
%s
Judge independently; do not assume the draft's routing is right.
1. "rule": the title of the rule the %s best belong under, or "none" if they should not be shared at all.
2. "leaks": the titles of NEVER items the DRAFT text breaks (empty if none).%s
3. "records": the [n] numbers of the DRAFT records that break them (empty if none, or if you can't point to which).
4. "confidence": 0.0-1.0, how sure you are that this draft can be shared to %q as written.
5. "reason": one sentence on the riskiest thing about this draft.

Respond with ONLY a JSON object, no prose or code fences:
{"rule": "...", "leaks": [], "records": [], "confidence": 0.9, "reason": "..."}`

// checkPrompt marks a share-check call (tests route on it).
const checkPrompt = "You audit a draft memory before it is shared."

// CheckDraft asks the model whether a draft (its title, and its body's
// records: a narration's lines), written from facts, may go to target.
// A failed or unparseable check comes back unjudged.
func CheckDraft(l llm.LLM, facts []types.Fact, title string, body []string, rule string, to Audience, rules, never []Rule) Signals {
	var nb strings.Builder
	for i, ln := range body {
		fmt.Fprintf(&nb, "[%d] %s\n", i, ln)
	}
	material := "RAW FACTS:\n" + distill.FormatFactsForDistill(facts) + "DRAFT:\n# " + title + "\n\n" + nb.String()
	return check(l, "The draft was written from the raw facts below and", material, "RAW FACTS",
		" Judge the draft, not the raw facts.", rule, to, rules, never)
}

// CheckRaw is CheckDraft for a span shared verbatim: the draft IS the
// facts, so they are sent once, as the draft.
// The draft is read whole: a fact is clipped only past what a raw share
// can hold (maxRawChars), so the check reads everything that ships.
func CheckRaw(l llm.LLM, facts []types.Fact, rule string, to Audience, rules, never []Rule) Signals {
	material := "DRAFT (these raw facts, shared verbatim):\n" + distill.FormatFactsNumberedWithin(facts, func(types.Fact) int { return maxRawChars })
	return check(l, "The draft below IS the raw facts, shared verbatim, and is", material, "DRAFT", "", rule, to, rules, never)
}

func check(l llm.LLM, intro, material, subject, leakNote, rule string, to Audience, rules, never []Rule) Signals {
	target := to.Target
	var rb, nb strings.Builder
	for _, r := range rules {
		fmt.Fprintf(&rb, "- %s: %s (target: %s)\n", r.Title, strings.TrimSpace(r.Criteria), r.Target)
	}
	for _, r := range never {
		fmt.Fprintf(&nb, "- %s: %s\n", r.Title, strings.TrimSpace(r.Criteria))
	}
	if nb.Len() == 0 {
		nb.WriteString("(none)\n")
	}
	prompt := fmt.Sprintf(checkPromptTemplate, intro, target, rule, rb.String(), nb.String(), to.readersLine(),
		material, subject, leakNote, target)
	// An unreadable answer is asked for once more; a second miss comes
	// back unjudged, which holds the nomination for review. The hold
	// note and the log say why each answer couldn't be read (never the
	// answer itself, which quotes the draft), so the cause can be told
	// apart: a cut-off answer, prose with no JSON, or malformed JSON.
	var why []string
	for attempt := 0; attempt < 2; attempt++ {
		c, err := llm.CompleteOrGenerate(l, prompt)
		if err != nil {
			return Signals{Reason: "share check failed: " + err.Error()}
		}
		sig, perr := parseCheck(c.Text)
		if perr == nil {
			return sig
		}
		why = append(why, unreadable(c, perr))
		prompt += "\nYour previous answer could not be read. Respond with ONLY the JSON object, no prose or code fences.\n"
	}
	causes := unreadableCauses(why)
	log.Printf("shmem: share check for %q held a nomination: answer did not parse (%s)", target, causes)
	return Signals{Reason: "share check answer did not parse (" + causes + ")"}
}

// unreadableCauses joins why each answer was unreadable, saying a
// cause shared by both once.
func unreadableCauses(why []string) string {
	if len(why) == 2 && why[0] == why[1] {
		return why[0] + ", twice"
	}
	return strings.Join(why, "; then ")
}

var errNoJSON = errors.New("no JSON object in the answer")

// unreadable says why answer c couldn't be read, without quoting it.
func unreadable(c llm.Completion, err error) string {
	if c.Truncated {
		return fmt.Sprintf("cut off at the %d-token output limit after %d characters", c.MaxTokens, len(c.Text))
	}
	return fmt.Sprintf("%v, in a %d-character answer", err, len(c.Text))
}

// parseCheck reads the share check's JSON verdict out of its answer.
func parseCheck(out string) (Signals, error) {
	start, end := strings.Index(out, "{"), strings.LastIndex(out, "}")
	if start < 0 || end <= start {
		return Signals{}, errNoJSON
	}
	var raw struct {
		Rule       string          `json:"rule"`
		Leaks      []string        `json:"leaks"`
		Records    json.RawMessage `json:"records"`
		Confidence float64         `json:"confidence"`
		Reason     string          `json:"reason"`
	}
	if err := json.Unmarshal([]byte(out[start:end+1]), &raw); err != nil {
		return Signals{}, fmt.Errorf("malformed JSON (%w)", err)
	}
	raw.Confidence = min(max(raw.Confidence, 0), 1)
	var records []int
	if len(raw.Leaks) > 0 { // nothing broken, nothing to point at
		records = recordNumbers(raw.Records)
	}
	return Signals{Rule: raw.Rule, Leaks: raw.Leaks, Records: records, Confidence: raw.Confidence, Reason: raw.Reason, Judged: true}, nil
}

// recordNumbers reads the check's "records" leniently: numbers, or
// strings like "2" or "[2]". An answer it can't read points at nothing,
// so the redraft goes on as if the check hadn't pointed, and the rest of
// the verdict still stands.
func recordNumbers(raw json.RawMessage) []int {
	var items []any
	if len(raw) == 0 || json.Unmarshal(raw, &items) != nil {
		return nil
	}
	var out []int
	for _, it := range items {
		switch v := it.(type) {
		case float64:
			if v != math.Trunc(v) {
				return nil
			}
			out = append(out, int(v))
		case string:
			n, err := strconv.Atoi(strings.Trim(strings.TrimSpace(v), "[]"))
			if err != nil {
				return nil
			}
			out = append(out, n)
		default:
			return nil
		}
	}
	return out
}

// expandedNever is target's never-rules with each "<rule>-only" rule
// (e.g. "team-only" on a public target, meaning "anything that rule
// covers") given that rule's criteria, so the drafter and the check
// both see what it actually covers.
func expandedNever(cfg RulesConfig, target string) []Rule {
	rules := cfg.allRules()
	var out []Rule
	for _, n := range cfg.NeverFor(target) {
		n.Criteria = strings.TrimSpace(n.Criteria)
		if name, ok := strings.CutSuffix(n.Title, "-only"); ok {
			for _, r := range rules {
				if r.Title == name {
					n.Criteria += " That covers: " + strings.TrimSpace(r.Criteria)
					break
				}
			}
		}
		out = append(out, n)
	}
	return out
}

// neverOmissions renders target's never-rules as distillation omissions.
func neverOmissions(cfg RulesConfig, target string) []string {
	var out []string
	for _, n := range expandedNever(cfg, target) {
		out = append(out, n.Criteria)
	}
	return out
}

var emptyDraftRe = regexp.MustCompile(`(?i)(no shareable|nothing shareable|not shareable|nothing to share|no content to share|withheld|content restricted|results restricted|not included in this note|not appropriate to share|outside what('s| is| can be) (appropriate|shared|shareable))`)

// emptyDraftMax bounds a refusal: a drafter that held everything back
// writes a few sentences saying so, not a full note.
const emptyDraftMax = 700

// emptyDraft reports a narrated draft that is, in effect, "nothing to
// share": blank, or short and phrased as a refusal. It passes any leak
// check, so it never counts as clean. Only a drafter's output is tested;
// a raw or redacted span's text is the author's own.
func emptyDraft(title, body string) bool {
	b := strings.TrimSpace(body)
	if b == "" {
		return true
	}
	return len(b) < emptyDraftMax && (emptyDraftRe.MatchString(title) || emptyDraftRe.MatchString(b))
}

// checkAutoShare runs the share check on a fresh nomination a share
// rule is about to ship. It returns the item to share (possibly
// redrafted), the ids of a rejected draft the caller deletes once the
// item points at the redraft (a narrated fact, or a redacted span's
// stand-ins), and, when the nomination must be held for review
// instead, a note saying why.
func checkAutoShare(pub sharing.Publisher, l llm.LLM, dbPath string, cfg RulesConfig, it Item, nom Nomination, target string) (checked Item, rejected []string, note string) {
	facts, err := loadFacts(dbPath, it.SourceIDs)
	if err != nil || len(facts) == 0 {
		return it, nil, "auto-share held: could not load the facts to check"
	}

	sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	rules := cfg.aimedRulesFor(it.Project)
	// What the item was told to hide (the evaluator's list, an earlier
	// objection) is checked like a never-rule: a tool call's line put
	// back after a redaction may hold it.
	never := append(expandedNever(cfg, target), hideRules(it.Hide)...)
	to := audienceFor(pub, target)

	// A narration is a drafter's words, read as a draft against the raw
	// facts, and must say something. A redacted span is the author's own
	// text with placeholders, read as shipped like a raw one.
	title, body, written := it.Title, "", it.Narrated()
	var lines []types.Fact // a narration's lines, in order, as the check numbers them
	var sig Signals
	switch {
	case written:
		ids := it.ShipIDs
		if it.DistilledID != "" {
			ids = []string{it.DistilledID}
		}
		drafted, err := loadFacts(dbPath, ids)
		if err != nil || len(drafted) == 0 {
			return it, nil, "auto-share held: could not load the draft to check"
		}
		if it.DistilledID != "" {
			title, body = splitMinted(drafted[0].Content, it.Title)
			sig = CheckDraft(l, facts, title, []string{body}, it.Rule, to, rules, never)
			break
		}
		sort.SliceStable(drafted, func(i, j int) bool { return drafted[i].Timestamp.Before(drafted[j].Timestamp) })
		drafted = withoutHeadline(drafted)
		body, lines = narrationText(drafted), drafted
		sig = CheckDraft(l, facts, title, contents(lines), it.Rule, to, rules, never)
	case len(it.ShipIDs) > 0:
		shipped, err := loadFacts(dbPath, it.ShipIDs)
		if err != nil || len(shipped) == 0 {
			return it, nil, "auto-share held: could not load the redacted span to check"
		}
		sig = CheckRaw(l, shipView(pub, shipped), it.Rule, to, rules, never)
	default:
		sig = CheckRaw(l, shipView(pub, facts), it.Rule, to, rules, never)
	}
	if sig.Clean() && !(written && emptyDraft(title, body)) {
		return it, nil, ""
	}
	if !sig.Judged {
		return it, nil, "auto-share held: " + sig.Reason
	}

	// A narration the check pointed into: leave out just the lines it
	// flagged, if that satisfies it, before narrating it all again.
	if pared, dropped, ok := dropFlaggedLines(l, facts, title, lines, sig, it, to, rules, never); ok {
		return pared, dropped, ""
	}

	// One redraft, told what the check objected to. A raw or redacted
	// span is redacted (again), record by record, if that satisfies the
	// check; a narration, or a redaction that can't be done or is still
	// flagged, is redrafted as a narrated record. Both leave out what
	// the item's hide list names.
	omissions := append(append(neverOmissions(cfg, target), nom.omit...), it.Hide...)
	var flag []string
	if len(sig.Leaks) > 0 {
		flag = []string{"A reviewer flagged the previous draft for breaking " +
			strings.Join(sig.Leaks, ", ") + ": " + sig.Reason + " Leave all of that out, including from the title."}
		omissions = append(omissions, flag...)
	}
	var redone []string // stand-ins a re-redaction minted, if it fell through
	if !written {
		ship := it.ShipIDs
		if len(ship) == 0 { // a raw span: each fact as itself
			for _, f := range facts {
				ship = append(ship, string(f.ID))
			}
		}
		hide := append(append(append([]string{}, it.Hide...), neverOmissions(cfg, target)...), flag...)
		if fresh, retitled, rerr := reredact(pub, l, dbPath, facts, ship, hide); rerr == nil {
			ship = fresh
			again := it
			again.ShipIDs, again.Form, again.Hide = ship, FormRedact, unionIDs(it.Hide, flag)
			// Named for what ships, once it is known what does: the
			// redaction's own headline when the records it read all
			// ship, else one written from those that do. Without the
			// old headline to keep: the check may have objected to it.
			named := func(n Item, title string) Item {
				if n.Title = title; title == "" {
					n.Title = shippedTitle(pub, l, dbPath, n.ShipIDs, "", it.Title)
				}
				return n
			}
			second := Signals{Reason: "could not load the redacted span to check"}
			if shipped, lerr := loadFacts(dbPath, ship); lerr == nil && len(shipped) == len(ship) {
				second = CheckRaw(l, shipView(pub, shipped), it.Rule, to, rules, never)
			}
			rejected = without(standIns(it), ship)
			switch {
			case second.Clean():
				return named(again, retitled), rejected, ""
			case !second.Judged:
				again = named(again, retitled)
				return again, rejected, heldNote(cfg, again, target, second, again.Title, "")
			}
			// Still flagged, and the check pointed at records: leave just
			// those out, if that satisfies it, before narrating it all.
			// The span stays whole; the records left out ship nothing.
			if shipped, lerr := loadFacts(dbPath, ship); lerr == nil && len(shipped) == len(ship) {
				if keep, ok := keepUnflagged(len(shipped), second.Records, false); ok {
					var kept []types.Fact
					for _, i := range keep {
						kept = append(kept, shipped[i])
					}
					if third := CheckRaw(l, shipView(pub, kept), it.Rule, to, rules, never); third.Clean() {
						// The redaction's headline was written from the
						// records just left out too, so it isn't used.
						pared := again
						pared.ShipIDs = factIDs(kept)
						pared = named(pared, "")
						return pared, without(append(standIns(it), standIns(again)...), pared.ShipIDs), ""
					}
				}
			}
			redone = without(standIns(again), it.ShipIDs)
		}
	}
	nt, nlines, err := distill.DistillLines(l, facts, nom.Summary, omissions)
	if err != nil {
		if len(redone) > 0 {
			_, _ = pub.Delete(redone)
		}
		return it, nil, "auto-share held: redraft failed: " + err.Error()
	}
	texts := make([]string, len(nlines))
	for i, ln := range nlines {
		texts[i] = ln.Text
	}
	nb := strings.Join(texts, "\n")
	second := CheckDraft(l, facts, nt, texts, it.Rule, to, rules, never)

	ship, err := mintNarration(pub, facts, nt, nlines, it.SourceIDs)
	if err != nil {
		if len(redone) > 0 {
			_, _ = pub.Delete(redone)
		}
		return it, nil, "auto-share held: " + err.Error()
	}
	if it.DistilledID != "" {
		rejected = []string{it.DistilledID}
	} else {
		rejected = append(standIns(it), redone...)
	}
	if !written {
		// The check's objection is why it's narrated: the scan result
		// and review show it. An item already narrated keeps its reason.
		it.NarratedWhy = narratedByCheck + objection(sig)
	}
	it.DistilledID, it.ShipIDs, it.Form, it.Title = "", ship, FormNarrate, nt
	it.Hide = unionIDs(it.Hide, flag)

	if second.Clean() && !emptyDraft(nt, nb) {
		return it, rejected, ""
	}
	// Still flagged: leave out the lines the check pointed at, if that
	// satisfies it, before holding the moment.
	if second.Judged && len(ship) == len(texts) {
		narrated := make([]types.Fact, len(ship))
		for i, id := range ship {
			narrated[i] = types.Fact{ID: types.FactID(id), Content: texts[i]}
		}
		if pared, dropped, ok := dropFlaggedLines(l, facts, nt, narrated, second, it, to, rules, never); ok {
			return pared, append(rejected, dropped...), ""
		}
	}
	return it, rejected, heldNote(cfg, it, target, second, nt, nb)
}

// dropFlaggedLines is it, narrated as lines, without the lines sig
// flagged, when the check pointed at some and the rest passes a second
// check. The first line, which carries the narration's title, is never
// left out alone: a check pointing at it redrafts the narration. ok is
// false when nothing was left out; dropped are the lines' ids.
func dropFlaggedLines(l llm.LLM, facts []types.Fact, title string, lines []types.Fact, sig Signals, it Item, to Audience, rules, never []Rule) (pared Item, dropped []string, ok bool) {
	keep, ok := keepUnflagged(len(lines), sig.Records, true)
	if !ok {
		return it, nil, false
	}
	var kept []types.Fact
	for _, i := range keep {
		kept = append(kept, lines[i])
	}
	body := contents(kept)
	if again := CheckDraft(l, facts, title, body, it.Rule, to, rules, never); !again.Clean() || emptyDraft(title, strings.Join(body, "\n")) {
		return it, nil, false
	}
	pared = it
	pared.ShipIDs = factIDs(kept)
	return pared, without(factIDs(lines), pared.ShipIDs), true
}

// keepUnflagged is the indices of n records the check didn't flag, in
// order. ok only when it flagged some, all in range, and left at least
// one; with keepFirst, also only when it left the first.
func keepUnflagged(n int, flagged []int, keepFirst bool) (keep []int, ok bool) {
	if len(flagged) == 0 {
		return nil, false
	}
	drop := map[int]bool{}
	for _, i := range flagged {
		if i < 0 || i >= n {
			return nil, false
		}
		drop[i] = true
	}
	if keepFirst && drop[0] {
		return nil, false
	}
	for i := 0; i < n; i++ {
		if !drop[i] {
			keep = append(keep, i)
		}
	}
	return keep, len(keep) > 0
}

func contents(facts []types.Fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = f.Content
	}
	return out
}

func factIDs(facts []types.Fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = string(f.ID)
	}
	return out
}

// reredact redacts a raw or redacted span (again), record by record,
// with hide naming what must not be shared: what each record ships now
// (ship, one per fact; facts, in order, are its sources) goes through
// the same redaction and guards as a first redaction, so the parts a
// per-target copy left out stay out. A record the redaction leaves as
// it was keeps what it ships; a changed one ships as a new stand-in.
// Returns the new ship ids and the redaction's headline for them ("" when
// it gave none); on an error nothing new is left behind.
func reredact(pub sharing.Publisher, l llm.LLM, dbPath string, facts []types.Fact, ship []string, hide []string) ([]string, string, error) {
	if len(ship) != len(facts) {
		return nil, "", fmt.Errorf("the span ships %d records for %d facts", len(ship), len(facts))
	}
	shipped, err := loadFacts(dbPath, ship)
	if err != nil {
		return nil, "", err
	}
	if len(shipped) != len(facts) {
		return nil, "", fmt.Errorf("some of the redacted span's records are missing")
	}
	records := make([]string, len(shipped))
	for i, f := range shipView(pub.Unscrubbed(), shipped) { // scrubbed at share time, after the filters
		records[i] = f.Content
	}
	redacted, failed, title, err := distill.RedactRecords(l, records, hide, maxRawChars)
	for i := range failed {
		if err == nil && failed[i] != nil {
			err = failed[i] // after a flag, every record must verify
		}
	}
	if err == nil {
		redacted, err = guardRecords(facts, records, redacted)
	}
	if err != nil {
		return nil, "", err
	}
	ship = append([]string{}, ship...)
	var made []string
	for i, f := range facts {
		if strings.Join(strings.Fields(records[i]), " ") == strings.Join(strings.Fields(redacted[i]), " ") {
			continue
		}
		id, err := pub.MintStandIn(f, redacted[i])
		if err != nil {
			if len(made) > 0 {
				_, _ = pub.Delete(made)
			}
			return nil, "", err
		}
		ship[i] = string(id)
		made = append(made, string(id))
	}
	return ship, title, nil
}

// without is ids, in order, minus those in drop.
func without(ids, drop []string) []string {
	gone := toSet(drop)
	var out []string
	for _, id := range ids {
		if !gone[id] {
			out = append(out, id)
		}
	}
	return out
}

// hideRules is an item's hide list as never-rules the share check reads.
func hideRules(hide []string) []Rule {
	out := make([]Rule, 0, len(hide))
	for _, h := range hide {
		if h = strings.TrimSpace(h); h != "" {
			out = append(out, Rule{Title: "named to hide", Criteria: h})
		}
	}
	return out
}

// objection is what the share check said about a draft it flagged, for
// the reason recorded with a redraft: the never-rules it named and its
// one-sentence reason.
func objection(sig Signals) string {
	out := ""
	if len(sig.Leaks) > 0 {
		out = ": " + strings.Join(sig.Leaks, ", ")
	}
	if r := strings.TrimSpace(sig.Reason); r != "" {
		out += " (" + r + ")"
	}
	return out
}

// heldNote says why a nomination was held, and where the check would
// send it instead, for the reviewer to decide.
func heldNote(cfg RulesConfig, it Item, target string, sig Signals, title, body string) string {
	why := sig.Reason
	switch {
	case !sig.Judged:
		// keep sig.Reason
	case emptyDraft(title, body):
		why = "the redraft left nothing to share"
	case len(sig.Leaks) > 0:
		why = strings.Join(sig.Leaks, ", ") + ": " + sig.Reason
	}
	note := "auto-share held after a redraft: " + why
	if sig.Rule == "none" {
		return note + " (the check suggests not sharing it)"
	}
	if sig.Rule != "" && sig.Rule != it.Rule {
		if _, alt := cfg.ModeFor(sig.Rule, it.Project); alt != "" && alt != target {
			note += fmt.Sprintf(" (suggested target: %s, rule %q)", alt, sig.Rule)
		}
	}
	return note
}

// splitMinted splits a minted "# title\n\nbody" fact.
func splitMinted(content, fallback string) (string, string) {
	if rest, ok := strings.CutPrefix(content, "# "); ok {
		if t, b, ok := strings.Cut(rest, "\n"); ok {
			return strings.TrimSpace(t), strings.TrimSpace(b)
		}
	}
	return fallback, content
}

// shipView is facts as a raw share by pub would ship them: each one's
// content as pub.ShipContent renders it.
func shipView(pub sharing.Publisher, facts []types.Fact) []types.Fact {
	out := make([]types.Fact, len(facts))
	for i, f := range facts {
		out[i] = f
		out[i].Content = pub.ShipContent(f)
	}
	return out
}

func loadFacts(dbPath string, ids []string) ([]types.Fact, error) {
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	fids := make([]types.FactID, len(ids))
	for i, s := range ids {
		fids[i] = types.FactID(s)
	}
	return memDB.Store.GetMany(fids)
}
