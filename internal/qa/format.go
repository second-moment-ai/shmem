package qa

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sessionGap is the maximum time between facts in the same auto-session.
const sessionGap = 30 * time.Minute

// structuralMeta are the metadata keys FormatContext consumes itself to
// build the session/turn scaffolding. Everything else is caller-supplied
// provenance and gets surfaced to the synthesis model — see factAttribution.
//
// Three of these are load-bearing, not defensive. shmem itself writes
// caller_user, caller_agent, project and dedup_key into the metadata map on
// every insert (internal/sync/sync.go:110-124) in addition to storing them
// as columns, so anything shmem-injected appears on 100% of facts and would
// drown the fields that actually discriminate.
//
// project is the one shmem-injected key deliberately NOT excluded: unlike
// the others it is real provenance the model has no other way to see, since
// FormatContext never renders fact.Project. On a single-project result set
// it hoists into the preamble automatically; on a cross-project one it is
// exactly the signal you want per fact.
//
// dedup_key is excluded because it is internal idempotency plumbing that
// restates kind/repo/number in one high-cardinality string
// ("apache/datafusion:pull_request:15591") — pure token cost on every
// ingested fact, no information the other keys don't already carry.
var structuralMeta = map[string]bool{
	"session_id": true,
	"turn_idx":   true,

	// Capture bookkeeping beside session_id: which subagent, and where the
	// harness keeps the transcript. A file path is noise to the reader.
	types.MetaSubagentID:     true,
	types.MetaTranscriptPath: true,

	// The message tree: transcript entry and tool-call ids. Opaque ids
	// the reader cannot use.
	types.MetaMessageID:       true,
	types.MetaParentMessageID: true,
	types.MetaToolUseID:       true,
	types.MetaParentToolUseID: true,
	types.MetaPromptHash:      true,
	types.MetaReplyHash:       true,
	types.MetaParentFactID:    true,

	// A read's returned fact ids (see internal/readfact).
	readfact.KeyReturned: true,

	"caller_agent": true,
	"caller_user":  true,
	"dedup_key":    true,
	"id":           true, // sync-plumbing mirror; never useful to a synthesis model
	"via":          true, // replica-arrival marker (sweep/pull/wire); local trust state
	"author_stamp": true, // device-qualified author (alice@laptop); caller_user's twin

	// Share pipeline bookkeeping. A narrated line says so in its own
	// label (see the session formatter), and its provenance would repeat
	// the whole span's fact ids on every line.
	types.MetaNarrated:   true,
	"redacted_by":        true,
	"distilled_from":     true,
	"edited_from":        true,
	types.MetaEditedFrom: true,

	// Capture provenance. It reaches the model only as an own fact's
	// stamp line (see stampLine), never as attribution: as attribution it
	// would also flip the context to "Records from" framing, and a
	// teammate's stamps must not reach the model at all.
	types.StampRepo:          true,
	types.StampBranch:        true,
	types.StampDir:           true,
	types.StampHost:          true,
	types.StampCloud:         true,
	types.StampProjectSource: true,
	types.StampAppProject:    true,

	// How a user fact was captured, under its new name (types.MetaCapture).
	// The legacy capture key it is written beside is not on this list,
	// and shows as before; the new one would only repeat it.
	types.MetaCapture: true,

	// Who wrote a captured user-role turn ("agent"). Capture bookkeeping
	// like the stamps: as attribution it would flip plain conversation to
	// "Records from" framing.
	"origin": true,
}

// isStructural reports whether a metadata key stays out of attribution:
// a structuralMeta key, or any provenance stamp, including ones added
// after this list was written.
func isStructural(k string) bool { return structuralMeta[k] || types.IsStampKey(k) }

// attributionOrder fixes the order of the provenance fields most likely to
// help a synthesis model rank and discard facts. Keys outside this list are
// appended alphabetically rather than dropped — an unfamiliar corpus must
// still get its metadata through, and we cannot enumerate every schema a
// caller might attach.
var attributionOrder = []string{
	"kind", "number", "author", "state", "review_state",
	"path", "subject_title", "labels", "reviewers", "url",
}

// hasAttribution reports whether a fact carries any non-structural metadata.
// Kept separate from factAttribution so the "is this a corpus or a chat log?"
// check doesn't build and throw away a string per fact.
func hasAttribution(f types.Fact) bool {
	for k, v := range f.Metadata {
		if v != "" && !isStructural(k) {
			return true
		}
	}
	return false
}

// factAttribution renders a fact's non-structural metadata as a compact
// parenthetical. Returns "" when a fact carries no provenance, which is what
// keeps plain conversational memory byte-identical to the previous format.
//
// Why this exists: retrieval used metadata to filter and then FormatContext
// threw it away, so the model saw only "[15:04] <content>". On a structured
// corpus that discards exactly the fields needed to tell a merged 2023 PR
// from an open one — and the model, unable to see the difference, answers
// confidently and wrongly. Measured on an apache/datafusion corpus: "which
// open PRs are approved but unmerged?" returned a PR merged in December
// 2023. With attribution, at the same fact count, it correctly reported none
// present.
//
// skip holds keys hoisted into the context preamble because they are
// constant across the whole result set; repeating those per fact is pure
// token cost with no discriminating value.
func factAttribution(f types.Fact, skip map[string]bool) string {
	if len(f.Metadata) == 0 {
		return ""
	}
	seen := make(map[string]bool, len(f.Metadata))
	parts := make([]string, 0, len(f.Metadata))
	add := func(k string) {
		v := f.Metadata[k]
		if v == "" || isStructural(k) || seen[k] || skip[k] {
			return
		}
		seen[k] = true
		if k == "number" {
			// "#24471" reads as an issue/PR reference; "number=24471"
			// reads as a quantity.
			parts = append(parts, "#"+v)
			return
		}
		parts = append(parts, k+"="+v)
	}
	for _, k := range attributionOrder {
		add(k)
	}
	rest := make([]string, 0, len(f.Metadata))
	for k, v := range f.Metadata {
		if v != "" && !isStructural(k) && !seen[k] {
			rest = append(rest, k)
		}
	}
	sort.Strings(rest)
	for _, k := range rest {
		add(k)
	}
	if len(parts) == 0 {
		return ""
	}
	return "(" + strings.Join(parts, ", ") + ")"
}

// constantMeta finds non-structural keys that carry one identical value on
// every fact in the set, and returns them for hoisting into a preamble.
//
// A field with the same value everywhere says nothing about which record to
// trust — repeating repo=apache/datafusion on all 79,523 records buys the
// model nothing and costs tokens on every one. State it once instead.
//
// Presence on *every* fact is required, deliberately. A key that appears on
// only some records is itself discriminating information (state=open appears
// only on open PRs), and hoisting it would erase the distinction the model
// needs.
func constantMeta(facts []types.Fact) (skip map[string]bool, preamble []string) {
	if len(facts) < 2 {
		return nil, nil
	}
	vals := make(map[string]string)
	counts := make(map[string]int)
	varying := make(map[string]bool)
	for _, f := range facts {
		for k, v := range f.Metadata {
			if isStructural(k) || v == "" {
				continue
			}
			if prev, ok := vals[k]; ok && prev != v {
				varying[k] = true
				continue
			}
			vals[k] = v
			counts[k]++
		}
	}
	var keys []string
	for k, n := range counts {
		if varying[k] || n != len(facts) {
			continue
		}
		keys = append(keys, k)
	}
	if len(keys) == 0 {
		return nil, nil
	}
	sort.Strings(keys)
	skip = make(map[string]bool, len(keys))
	preamble = make([]string, 0, len(keys))
	for _, k := range keys {
		skip[k] = true
		preamble = append(preamble, k+"="+vals[k])
	}
	return skip, preamble
}

// hasProvenance reports whether any fact in the set carries provenance.
// Drives the framing choice: a set of GitHub records is not a conversation,
// and labelling it "Conversation at 14:02" tells the synthesis model to
// reason about ingested records as dialogue turns.
func hasProvenance(facts []types.Fact) bool {
	for _, f := range facts {
		if hasAttribution(f) {
			return true
		}
	}
	return false
}

// sessionGroup holds facts belonging to a single session.
type sessionGroup struct {
	sessionID string
	person    string
	machine   string
	facts     []types.Fact
}

// labelMachines reports whether groups should name the machine they were
// written on: only when the facts name more than one, so a question like
// "what did I do on my laptop?" can be answered. A set from one machine,
// or with no machine stamps at all (the benchmark corpus, the Claude
// app), formats exactly as before.
func labelMachines(facts []types.Fact) bool {
	first := ""
	for _, f := range facts {
		m := f.Machine()
		if m == "" {
			continue
		}
		if first == "" {
			first = m
		} else if m != first {
			return true
		}
	}
	return false
}

// factPerson returns the person a fact belongs to (see types.Fact.Person).
// Two spellings of one person would read to the model as two people.
func factPerson(f types.Fact) string { return f.Person() }

// people decides whether a result set needs per-person labels, and how to
// name each person. Labels need a known asker, and appear only when they
// discriminate: some fact belongs to someone other than the asker. A single-author
// set that is the asker's own memory — and any set with no identity at all,
// like the benchmark corpus — formats exactly as before.
//
// Without labels, every "user" line reads to the synthesis model as the
// asker. Measured on a store holding a teammate's replicated project (70% of
// facts theirs): "what do you know about me?" answered with the teammate's
// quotes, work history and working style.
func people(facts []types.Fact, asker []string, names func(string) string) (*personLabels, string) {
	isAsker := make(map[string]bool, len(asker))
	askerName := ""
	for _, a := range asker {
		if a != "" {
			isAsker[a] = true
			askerName = a
		}
	}
	seen := make(map[string]bool)
	for _, f := range facts {
		if p := factPerson(f); p != "" {
			seen[p] = true
		}
	}
	// Every person seen is the asker under some spelling: a solo user whose
	// older facts carry the device stamp and newer ones the account is still
	// one person, and still unlabeled.
	askerOnly := len(isAsker) > 0
	for p := range seen {
		if !isAsker[p] {
			askerOnly = false
		}
	}
	// With no asker known there is nothing to match spellings against: one
	// person's device stamp and account read as two people. Label nothing.
	if len(seen) == 0 || len(isAsker) == 0 || askerOnly {
		return nil, ""
	}
	labels := &personLabels{isAsker: isAsker, askerName: askerName}
	labels.shown = shownNames(seen, isAsker, askerName, names)
	if n := labels.shown[askerName]; n != "" {
		labels.askerName = n
	}
	preamble := `(These memories come from more than one person. Each group is labeled with whose memory it is. The asker's own groups are marked "the asker", and "I", "me" and "my" in the question mean the asker. ` +
		pronounClause + ` Credit each statement to the person named.)`
	return labels, preamble
}

// pronounClause keeps the pronouns inside a memory from being resolved
// against the question. A person's line is what they typed to their own
// assistant, and it can quote other conversations: pasted into an agent, a
// Slack thread's "you" means someone in that thread. Read literally as the
// asker, a teammate's "i don't want you giving me esoteric commands" —
// said to his assistant — came back as the teammate calling the asker out.
// So the clause says only that a line's pronouns belong to that line's own
// context, not what they resolve to.
const pronounClause = `Pronouns inside a memory belong to that memory's own context: a "you" there is whoever that speaker was addressing (often their AI assistant, or someone in text they pasted), never automatically the asker.`

// personLabels names the people in a labeled result set. The asker is
// named by one identity however their facts spell it — author stamp on
// older facts, account on newer ones — so one person never reads as two.
type personLabels struct {
	isAsker   map[string]bool
	askerName string
	// shown maps an account to how it is shown, when that isn't the
	// account itself.
	shown map[string]string
}

// shownNames decides how each person is shown: by display name where one
// is known, else by account. Two people who share a name are both shown
// as "name <account>", so their memories never read as one person's.
func shownNames(seen, isAsker map[string]bool, askerName string, names func(string) string) map[string]string {
	if names == nil {
		return nil
	}
	accounts := make(map[string]bool, len(seen)+1)
	for p := range seen {
		if isAsker[p] {
			p = askerName
		}
		accounts[p] = true
	}
	list := make([]string, 0, len(accounts))
	for a := range accounts {
		list = append(list, a)
	}
	return ShownNames(list, names)
}

// ShownNames is how each of accounts is named alongside the others: by
// display name, with the account added as "name <account>" whenever the
// name could be mistaken for someone else's, because another of accounts
// shows the same name or has it as its account. An account with no name
// is shown as itself. Names are chosen by their owners, so this is what
// stops one person passing as another.
func ShownNames(accounts []string, names func(string) string) map[string]string {
	if names == nil {
		return nil
	}
	byShown := make(map[string][]string)
	named := make(map[string]string)
	for _, a := range accounts {
		shown := a
		if n := names(a); n != "" {
			named[a], shown = n, n
		}
		byShown[shown] = append(byShown[shown], a)
	}
	out := make(map[string]string, len(named))
	for a, n := range named {
		if len(byShown[n]) > 1 {
			n += " <" + a + ">"
		}
		out[a] = n
	}
	return out
}

// name is how a person's own lines are prefixed.
func (l *personLabels) name(p string) string {
	switch {
	case p == "":
		return "unknown"
	case l.isAsker[p]:
		return l.askerName
	case l.shown[p] != "":
		return l.shown[p]
	default:
		return p
	}
}

// header is the group tag: whose memory it is, and whether that is the asker.
func (l *personLabels) header(p string) string {
	if l.isAsker[p] {
		return "from " + l.askerName + ", the asker"
	}
	return "from " + l.name(p)
}

// FormatContext formats facts grouped by date and session with temporal structure.
//
// Output:
//
//	=== 2023/04/10 ===
//	--- Conversation at 17:50 ---
//	[17:50] I went to the gym today...
//	[17:51] That's great!
func FormatContext(facts []types.Fact, maxCharsPerFact int) string {
	return FormatContextFor(facts, maxCharsPerFact, nil)
}

// FormatContextFor is FormatContext for a known asker: asker lists the
// identities that mean "the person asking" (author stamp and account). When
// the facts span more than one person, each group is labeled with whose
// memory it is, and the asker's own groups are marked as the asker's.
func FormatContextFor(facts []types.Fact, maxCharsPerFact int, asker []string) string {
	return FormatContextNamed(facts, maxCharsPerFact, asker, nil)
}

// FormatContextNamed is FormatContextFor with display names: names gives a
// person's name by account ("" when unknown), and labels use it in place of
// the account.
func FormatContextNamed(facts []types.Fact, maxCharsPerFact int, asker []string, names func(string) string) string {
	context, _ := formatContext(facts, maxCharsPerFact, asker, names, newOwnership(asker, false), false)
	return context
}

// FormatContextNumbered is FormatContextNamed with each record labeled by
// a reference — "⟦3⟧ 15:04 …" in place of "[15:04] …" — so an answer can
// cite records (see citationClause). It returns the facts in the order
// they are labeled: records[n-1] is record ⟦n⟧. Labels follow the rendered
// order (by date, then session), not the order facts were passed in.
func FormatContextNumbered(facts []types.Fact, maxCharsPerFact int, asker []string, names func(string) string) (context string, records []types.Fact) {
	return formatContext(facts, maxCharsPerFact, asker, names, newOwnership(asker, false), true)
}

// formatContext renders facts as context. An own fact (per own) with
// capture provenance gets a stamp line: its header carries the stamps and
// its content moves to the next line. Nobody else's stamps are rendered.
func formatContext(facts []types.Fact, maxCharsPerFact int, asker []string, names func(string) string, own ownership, numbered bool) (string, []types.Fact) {
	if len(facts) == 0 {
		return "", nil
	}
	var records []types.Fact
	labels, peoplePreamble := people(facts, asker, names)
	machines := labelMachines(facts)

	dateMap := make(map[string]*[]sessionGroup)
	var dateOrder []string

	for _, fact := range facts {
		dateKey := fact.Timestamp.Format("2006/01/02")

		// Get or create session list for this date
		sessions, exists := dateMap[dateKey]
		if !exists {
			s := make([]sessionGroup, 0)
			sessions = &s
			dateMap[dateKey] = sessions
			dateOrder = append(dateOrder, dateKey)
		}

		// Groups never span people once labels are on: a label names one
		// person, and time-proximity grouping would otherwise fold two
		// people's concurrent sessions into one.
		person := ""
		if labels != nil {
			person = factPerson(fact)
		}
		machine := ""
		if machines {
			machine = fact.Machine()
		}

		sid := ""
		if fact.Metadata != nil {
			sid = fact.Metadata["session_id"]
		}
		if sid == "" {
			sid = assignSession(fact, *sessions, person, machine)
		}

		// Find or create session
		found := false
		for i := range *sessions {
			if (*sessions)[i].sessionID == sid && (*sessions)[i].person == person && (*sessions)[i].machine == machine {
				(*sessions)[i].facts = append((*sessions)[i].facts, fact)
				found = true
				break
			}
		}
		if !found {
			*sessions = append(*sessions, sessionGroup{sessionID: sid, person: person, machine: machine, facts: []types.Fact{fact}})
		}
	}

	// Sort dates
	sort.Strings(dateOrder)

	// Sort facts within each session by turn_idx then timestamp
	for _, dateKey := range dateOrder {
		sessions := dateMap[dateKey]
		for i := range *sessions {
			sort.Slice((*sessions)[i].facts, func(a, b int) bool {
				fa := (*sessions)[i].facts[a]
				fb := (*sessions)[i].facts[b]
				turnA := getTurnIdx(fa)
				turnB := getTurnIdx(fb)
				if turnA != turnB {
					return turnA < turnB
				}
				return fa.Timestamp.Before(fb.Timestamp)
			})
		}
	}

	// Facts carrying provenance are records, not a chat log. Everything
	// below this point that differs from the previous format is gated on
	// this flag, so a set of plain conversational facts — personal memory,
	// the benchmark corpus — formats exactly as it did before.
	provenance := hasProvenance(facts)
	groupLabel := "Conversation at"
	if provenance {
		groupLabel = "Records from"
	}

	var skip map[string]bool
	var parts []string
	if peoplePreamble != "" {
		parts = append(parts, sealContent(peoplePreamble), "")
	}
	if machines {
		parts = append(parts, `(These memories come from more than one machine. A group labeled "on <machine>" was written on that machine; an unlabeled group doesn't say where it was written.)`, "")
	}
	if provenance {
		var preamble []string
		skip, preamble = constantMeta(facts)
		if len(preamble) > 0 {
			parts = append(parts, "(all records below: "+oneLine(strings.Join(preamble, ", "))+")", "")
		}
	}

	for _, dateKey := range dateOrder {
		parts = append(parts, fmt.Sprintf("=== %s ===", dateKey))
		sessions := *dateMap[dateKey]

		// Sort sessions by first fact timestamp
		sort.Slice(sessions, func(i, j int) bool {
			return sessions[i].facts[0].Timestamp.Before(sessions[j].facts[0].Timestamp)
		})

		for _, sess := range sessions {
			startTime := sess.facts[0].Timestamp.Format("15:04")
			// caller_agent identifies the speaker in a conversation, which
			// is useful. On an ingested corpus it identifies whoever ran the
			// import — "claude-code" on every single row — and reads as
			// provenance it is not.
			agent := ""
			if !provenance {
				agent = sessionAgent(sess.facts)
			}
			var tags []string
			if labels != nil {
				tags = append(tags, labels.header(sess.person))
			}
			if agent != "" {
				tags = append(tags, agent)
			}
			if plainMachine(sess.machine) {
				tags = append(tags, "on "+sess.machine)
			}
			if len(tags) > 0 {
				parts = append(parts, fmt.Sprintf("--- %s %s (%s) ---", groupLabel, startTime, oneLine(strings.Join(tags, ", "))))
			} else {
				parts = append(parts, fmt.Sprintf("--- %s %s ---", groupLabel, startTime))
			}
			for _, fact := range sess.facts {
				ts := fact.Timestamp.Format("15:04")
				content := fact.Content
				if maxCharsPerFact > 0 && len(content) > maxCharsPerFact {
					content = content[:maxCharsPerFact] + "..."
				}
				// A person's own words carry their name, not just the group
				// header: in a long session the header is far from the line,
				// and a quote read alone is otherwise credited to the asker.
				// A narrated line is shmem's paraphrase of what happened, so
				// it says so: still the speaker's turn, not their words.
				narrated := types.IsNarrated(fact)
				switch {
				case labels != nil && fact.Source == types.SourceUser && narrated:
					content = labels.name(sess.person) + " [narrated]: " + content
				case labels != nil && fact.Source == types.SourceUser:
					content = labels.name(sess.person) + ": " + content
				case narrated:
					content = "[narrated] " + content
				}
				head := "[" + ts + "]"
				if numbered {
					records = append(records, fact)
					head = recordRef(len(records)) + " " + ts
				}
				if attr := factAttribution(fact, skip); attr != "" {
					content = attr + " " + content
				}
				// Sealed last, so the metadata and the name in front of
				// the content are covered along with it.
				content = sealContent(content)
				line := ""
				if !own.foreign(fact) {
					line = stampLine(fact)
				}
				if line != "" {
					parts = append(parts, head+" · "+line, content)
				} else {
					parts = append(parts, head+" "+content)
				}
			}
			parts = append(parts, "")
		}
		parts = append(parts, "")
	}

	return strings.Join(parts, "\n"), records
}

// structureLike matches a line that could be read as one of
// formatContext's own lines: a date or group header ("=== … ===",
// "--- … ---"), or the start of a record ("[15:04]", or "[3] 15:04", which
// is what a forged reference looks like once sealContent has made its
// brackets plain). It matches the shape, not one spelling: any run of three
// or more dashes or equals signs (any Unicode dash) around some text, with
// any Unicode spacing before it.
var structureLike = regexp.MustCompile(`^[\s\p{Z}]*(?:[\p{Pd}=]{3,}.*[^\p{Pd}=\s\p{Z}].*[\p{Pd}=]{3,}[\s\p{Z}]*$|\[\d{1,2}:\d{2}\]|\[\d+\][\s\p{Z}]*\d{1,2}:\d{2})`)

// isLineBreak reports whether r starts a new line for a reader: "\n" and
// the other characters text can use for one.
func isLineBreak(r rune) bool {
	switch r {
	case '\n', '\r', '\v', '\f', 0x85, 0x2028, 0x2029:
		return true
	}
	return false
}

// plainRefs replaces the record-reference brackets with plain ones, so
// nothing a writer supplied can carry a citable reference.
func plainRefs(s string) string {
	if strings.Contains(s, refOpen) || strings.Contains(s, refClose) {
		return strings.NewReplacer(refOpen, "[", refClose, "]").Replace(s)
	}
	return s
}

// sealContent keeps text a fact's writer supplied (its content, and the
// metadata and name shown with it) from passing as the structure around it.
// With sharing on the writer may be someone else, and their text sits in the
// same block as the headers and record references the model is told to
// trust. So the reference brackets become plain ones, and a line shaped
// like a header or a record start is quoted with "> ". Other text is
// unchanged.
func sealContent(s string) string {
	s = plainRefs(s)
	var b strings.Builder
	start := 0
	flush := func(end int) {
		if line := s[start:end]; structureLike.MatchString(line) {
			b.WriteString("> ")
		}
		b.WriteString(s[start:end])
	}
	for i, r := range s {
		if isLineBreak(r) {
			flush(i)
			b.WriteRune(r)
			start = i + utf8.RuneLen(r)
		}
	}
	flush(len(s))
	return b.String()
}

// machineName is what a machine label may look like: a host or computer
// name. The label comes from a fact's author stamp, which its writer sets.
var machineName = regexp.MustCompile(`^[\p{L}\p{N}._' -]{1,64}$`)

// plainMachine reports whether m is worth showing in a group header: set,
// and nothing but a name. Anything else is left out, not cleaned up.
func plainMachine(m string) bool {
	return machineName.MatchString(m) && !strings.Contains(m, "--")
}

// oneLine is for writer-supplied text that goes inside one of the
// context's own lines (a group header's labels, the shared-metadata
// preamble): it can't end the line it is in, or carry a reference.
func oneLine(s string) string {
	return strings.Map(func(r rune) rune {
		if isLineBreak(r) {
			return ' '
		}
		return r
	}, plainRefs(s))
}

// assignSession assigns a fact to an existing session of the same person and
// machine based on timestamp proximity, or generates a new auto-session ID.
func assignSession(fact types.Fact, sessions []sessionGroup, person, machine string) string {
	// Walk sessions in reverse order
	for i := len(sessions) - 1; i >= 0; i-- {
		sess := sessions[i]
		if sess.person != person || sess.machine != machine {
			continue
		}
		if len(sess.facts) > 0 {
			lastTS := sess.facts[len(sess.facts)-1].Timestamp
			diff := fact.Timestamp.Sub(lastTS)
			if diff < 0 {
				diff = -diff
			}
			if diff <= sessionGap {
				return sess.sessionID
			}
		}
	}
	return fmt.Sprintf("auto_%s", fact.Timestamp.Format("150405"))
}

// sessionAgent extracts the dominant caller_agent from a session's facts.
func sessionAgent(facts []types.Fact) string {
	agents := make(map[string]int)
	for _, f := range facts {
		if f.Metadata != nil {
			if agent := f.Metadata["caller_agent"]; agent != "" {
				agents[agent]++
			}
		}
	}
	if len(agents) == 0 {
		return ""
	}
	bestAgent := ""
	bestCount := 0
	for agent, count := range agents {
		if count > bestCount {
			bestAgent = agent
			bestCount = count
		}
	}
	return bestAgent
}

// getTurnIdx extracts turn_idx from metadata, or returns MaxInt.
func getTurnIdx(f types.Fact) int {
	if f.Metadata == nil {
		return math.MaxInt32
	}
	s, ok := f.Metadata["turn_idx"]
	if !ok {
		return math.MaxInt32
	}
	var idx int
	if _, err := fmt.Sscanf(s, "%d", &idx); err != nil {
		return math.MaxInt32
	}
	return idx
}
