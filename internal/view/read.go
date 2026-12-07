package view

import (
	"fmt"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
)

// ReadOptions tune Read. Zero values take the defaults.
type ReadOptions struct {
	// Project limits the read to one project's rows ("" reads all).
	Project string
	// Limit is how many rows to return. Default 5.
	Limit int
	// MaxExceptions caps the exceptions in each applicability group,
	// most relevant first: the requester's and general ones get it,
	// related ones half, others' a third. Default 25.
	MaxExceptions int
}

// Applicability groups, by whom an exception applies to relative to the
// person or organization a query names. They are also the order of
// precedence when rules conflict: the requester's own rules over their
// organization's, over general ones.
const (
	AppliesRequester = "requester" // the person the query names (or, naming only an org, that org)
	AppliesOrg       = "org"       // the requester's organization, or a colleague there
	AppliesRelated   = "related"   // a partial match: the same first name, another surname
	AppliesGeneral   = "general"   // no one in particular, or the user themself
	AppliesOthers    = "others"    // someone the query doesn't name
)

// ExceptionHit is an exception relevant to a query, with its row and
// whom it applies to relative to the query.
type ExceptionHit struct {
	store.ViewException
	Project string
	Key     string
	Applies string
	Score   float64
	// Also counts other exceptions in the same group that say the same
	// thing, folded into this one; AlsoWho names up to three of whom
	// they apply to.
	Also    int
	AlsoWho []string `json:",omitempty"`
}

// Hit is a row relevant to a query. Its exceptions are not carried on
// the row: Read ranks them directly, across rows, into Result.Exceptions.
type Hit struct {
	Row   store.ViewRow
	Score float64
}

// Result is what Read finds for a query.
type Result struct {
	// Requester holds the names in the query (a person, an
	// organization) that some exception applies to; empty when it
	// names none.
	Requester []string
	// Org holds those of the Requester names that name an organization
	// (or a repo) rather than a person.
	Org []string `json:",omitempty"`
	// Exceptions are grouped requester, related, general, others, each
	// most relevant first and cut to its cap.
	Exceptions []ExceptionHit
	// Omitted counts, per group, the relevant exceptions cut by the cap.
	Omitted map[string]int
	Rows    []Hit
	// Lessons are the lesson-layer rows (lesson:*), returned with every
	// result rather than ranked.
	Lessons []store.ViewRow `json:",omitempty"`
	// Checklist holds the lesson layer's deliverable checks: standing
	// rules about what finished work must contain, each worded as a
	// test an agent can apply to its own work before it ends. They are
	// taken out of the lesson rows' text, to be shown first.
	Checklist []string `json:",omitempty"`
}

// ChecklistTitle heads the deliverable checks wherever they are shown.
const ChecklistTitle = "Before you finish, check:"

// splitChecklist takes a lesson row's Deliverable checks section out of
// its text, returning the items and the rest.
func splitChecklist(summary string) ([]string, string) {
	items := sectionItems(summary, "deliverable checks")
	if len(items) == 0 {
		return nil, summary
	}
	for i, it := range items {
		items[i] = bullet(it)
	}
	var keep []string
	in := false
	for _, line := range strings.Split(summary, "\n") {
		if l := sectionLabel(line); l != "" {
			in = l == "deliverable checks"
		}
		if !in {
			keep = append(keep, line)
		}
	}
	return items, strings.TrimSpace(strings.Join(keep, "\n"))
}

// genericWho are words in an exception's who that don't identify anyone.
var genericWho = map[string]bool{
	"user": true, "person": true, "maintain": true, "maintainer": true, "develop": true, "developer": true,
	"owner": true, "issue": true, "author": true, "fork": true, "work": true, "their": true, "our": true,
	"all": true, "also": true, "team": true, "member": true, "contributor": true, "requester": true,
	"reporter": true, "unknown": true, "project": true, "repo": true, "repository": true, "internal": true,
}

// whoWord is a word of a who value or query, normalized, and whether it
// was written capitalized.
type whoWord struct {
	t   string
	cap bool
}

func splitWords(s string) []string {
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' })
}

func whoWords(s string) []whoWord {
	var out []whoWord
	seen := map[string]bool{}
	for _, raw := range splitWords(s) {
		toks := llm.FilterQueryTokens(raw)
		if len(toks) != 1 {
			continue // a stopword
		}
		t := llm.Stem(toks[0])
		if len(t) < 2 || genericWho[t] || seen[t] {
			continue
		}
		seen[t] = true
		r := []rune(raw)
		out = append(out, whoWord{t: t, cap: unicode.IsUpper(r[0])})
	}
	return out
}

func whoTokens(s string) []string {
	ws := whoWords(s)
	out := make([]string, len(ws))
	for i, w := range ws {
		out[i] = w.t
	}
	return out
}

// whoIndex weighs the words that appear in exceptions' who: a word few
// who values share (a name, an organization) identifies someone; one
// many share does not.
type whoIndex struct {
	n   int
	df  map[string]int
	cap map[string]int // who values that write the word capitalized
	ids map[string]int // hyphenated identifiers (repo names) in who values
	// whos are the distinct who values' words; persons and orgs the
	// words of the person: and org: row keys' names.
	whos          [][]string
	persons, orgs [][]string
}

func newWhoIndex(rows []store.ViewRow) *whoIndex {
	ix := &whoIndex{df: map[string]int{}, cap: map[string]int{}, ids: map[string]int{}}
	seen := map[string]bool{}
	for _, r := range rows {
		kind, name, _ := strings.Cut(r.Key, ":")
		if kind == "person" || kind == "org" {
			if ts := whoTokens(strings.ReplaceAll(name, "-", " ")); len(ts) > 0 {
				if kind == "person" {
					ix.persons = append(ix.persons, ts)
				} else {
					ix.orgs = append(ix.orgs, ts)
				}
			}
		}
		for _, e := range r.Exceptions {
			if e.Who == "" || seen[e.Who] {
				continue
			}
			seen[e.Who] = true
			ix.n++
			ix.whos = append(ix.whos, whoTokens(e.Who))
			for _, id := range identRe.FindAllString(strings.ToLower(e.Who), -1) {
				ix.ids[id]++
			}
			for _, w := range whoWords(e.Who) {
				ix.df[w.t]++
				if w.cap {
					ix.cap[w.t]++
				}
			}
		}
	}
	return ix
}

// weight is how strongly a who word identifies someone; 0 for a word no
// who uses or too many share.
func (ix *whoIndex) weight(t string) float64 {
	df := ix.df[t]
	if df == 0 || float64(df) > math.Max(2, float64(ix.n)/50) {
		return 0
	}
	return 1 + math.Log(float64(ix.n+1)/float64(df))
}

var identRe = regexp.MustCompile(`[A-Za-z0-9]+(?:[-_][A-Za-z0-9]+)+`)

// requester holds the query's words that name someone in a who, as
// runs: adjacent words with no punctuation between them name one
// entity, so "Priya Raman at Acme Corp" has two runs, a person and an
// organization.
type requester struct {
	words map[string]string // stem → the word as the query wrote it
	runs  [][]string        // stems, per entity
	// org marks the runs that name an organization or a repo rather
	// than a person; linked holds the other words of who values that
	// name both the requester person and their organization (a
	// surname), so the person is recognized without the organization.
	org    []bool
	linked map[string]bool
}

// classify marks which of the requester's runs name an organization:
// those the org: row keys name and the person: keys don't, and repo
// identifiers; a run neither or both name is a person when it comes
// first ("Priya at Acme Freight"), else an organization. It then links
// the surnames the who values give the requester person at their
// organization.
func (ix *whoIndex) classify(rq *requester) {
	rq.org = make([]bool, len(rq.runs))
	within := func(run []string, sets [][]string) bool {
		for _, set := range sets {
			all := true
			for _, t := range run {
				all = all && contains(set, t)
			}
			if all {
				return true
			}
		}
		return false
	}
	for i, run := range rq.runs {
		isOrg, isPerson := within(run, ix.orgs), within(run, ix.persons)
		switch {
		case strings.Contains(rq.words[run[0]], "-"):
			rq.org[i] = true
		case isOrg != isPerson:
			rq.org[i] = isOrg
		default:
			rq.org[i] = i > 0
		}
	}
	rq.linked = map[string]bool{}
	for _, who := range ix.whos {
		set := map[string]bool{}
		for _, t := range who {
			set[t] = true
		}
		if !rq.namesPerson(set) || !rq.namesOrg(set) {
			continue
		}
		for _, t := range who {
			if _, ok := rq.words[t]; !ok {
				rq.linked[t] = true
			}
		}
	}
}

func (rq *requester) hasPerson() bool {
	for _, o := range rq.org {
		if !o {
			return true
		}
	}
	return false
}

// namesPerson reports whether words name every person run (any word of
// it: a first name is enough).
func (rq *requester) namesPerson(words map[string]bool) bool {
	n := 0
	for i, run := range rq.runs {
		if rq.org[i] {
			continue
		}
		hit := false
		for _, t := range run {
			hit = hit || words[t]
		}
		if !hit {
			return false
		}
		n++
	}
	return n > 0
}

// namesOrg reports whether words name some organization run, all of it
// ("Acme Freight", not just "Acme", which may be a surname).
func (rq *requester) namesOrg(words map[string]bool) bool {
	for i, run := range rq.runs {
		if !rq.org[i] {
			continue
		}
		all := true
		for _, t := range run {
			all = all && words[t]
		}
		if all {
			return true
		}
	}
	return false
}

// own reports whether a who value's (or a person: key's) words name the
// requester person: their name, and no other identifying word unless
// the organization or a linked surname.
func (ix *whoIndex) own(rq requester, words map[string]bool) bool {
	if !rq.namesPerson(words) {
		return false
	}
	if rq.namesOrg(words) {
		return true
	}
	for t := range words {
		if _, ok := rq.words[t]; ok || rq.linked[t] || ix.weight(t) == 0 {
			continue
		}
		return false
	}
	return true
}

var queryTokRe = regexp.MustCompile(`[\pL\pN_]+(?:-[\pL\pN_]+)*|[^\pL\pN_\s]`)

// requester finds the query's words that name someone in a who. A name
// is a word the query writes capitalized and who values mostly write
// capitalized too ("Priya", "Acme"), or a hyphenated identifier that
// who values name too, such as a repo ("billing-api"); so "Add" opening
// a sentence is not a name.
func (ix *whoIndex) requester(query string) requester {
	rq := requester{words: map[string]string{}}
	var run []string
	flush := func() {
		if len(run) > 0 {
			key := strings.Join(run, " ")
			dup := false
			for _, r := range rq.runs {
				dup = dup || strings.Join(r, " ") == key
			}
			if !dup {
				rq.runs = append(rq.runs, run)
			}
			run = nil
		}
	}
	for _, tok := range queryTokRe.FindAllString(query, -1) {
		var stems []string
		if strings.Contains(tok, "-") {
			if ix.ids[strings.ToLower(tok)] > 0 {
				for _, w := range whoWords(tok) {
					if ix.weight(w.t) > 0 {
						stems = append(stems, w.t)
					}
				}
			}
		} else {
			for _, w := range whoWords(tok) {
				if w.cap && 2*ix.cap[w.t] >= ix.df[w.t] && ix.weight(w.t) > 0 {
					stems = append(stems, w.t)
				}
			}
		}
		if tok == "&" {
			continue // "Kettle & Crumb" is one name
		}
		if len(stems) == 0 {
			flush()
			continue
		}
		for _, t := range stems {
			if _, ok := rq.words[t]; !ok {
				rq.words[t] = tok
			}
			if !contains(run, t) {
				run = append(run, t)
			}
		}
		if strings.Contains(tok, "-") {
			flush()
		}
	}
	flush()
	return rq
}

// applicability places e relative to the requester, in order of
// precedence. When the query names a person: AppliesRequester when e's
// who (or its text) names that person and no one else (their
// organization or a surname linked to it may be named too);
// AppliesOrg when it names their organization, all of it, but not
// them (a colleague, or the organization itself); AppliesRelated when
// it names the person's first name with another identity. When the
// query names only organizations, AppliesRequester when it names one
// and AppliesRelated when it names part of one. Else AppliesOthers when
// its who names someone, AppliesGeneral when it names no one. strength
// (0..1) is how much of e's who the requester covers. With no
// requester, every exception is general.
func (ix *whoIndex) applicability(e store.ViewException, rq requester) (string, float64) {
	if len(rq.runs) == 0 {
		return AppliesGeneral, 0
	}
	// A who listing several people ("Edith Kim; Sofia Petrova") applies
	// to each: place it by the part that places it highest.
	if parts := strings.Split(e.Who, ";"); len(parts) > 1 {
		best, bestS := "", 0.0
		for _, p := range parts {
			x := e
			x.Who = p
			g, s := ix.applicability(x, rq)
			if best == "" || rank[g] < rank[best] || (g == best && s > bestS) {
				best, bestS = g, s
			}
		}
		return best, bestS
	}
	who := map[string]bool{}
	var whoW, matchW float64
	for _, t := range whoTokens(e.Who) {
		who[t] = true
		w := ix.weight(t)
		whoW += w
		if _, ok := rq.words[t]; ok {
			matchW += w
		}
	}
	// The text may name the entity ("Acme Corp uses tabs"); it must
	// name all of a run, since a lone word in prose ("add support for
	// ...") names no one.
	named := map[string]bool{}
	for t := range who {
		named[t] = true
	}
	text := map[string]bool{}
	for _, w := range whoWords(e.Text) {
		if w.cap || strings.Contains(e.Text, "-") {
			text[w.t] = true
		}
	}
	for _, run := range rq.runs {
		all := true
		for _, t := range run {
			all = all && text[t]
		}
		if all {
			for _, t := range run {
				named[t] = true
			}
		}
	}
	strength := 0.0
	if whoW > 0 {
		strength = matchW / whoW
	}
	if rq.hasPerson() {
		switch {
		case ix.own(rq, named):
			return AppliesRequester, math.Max(strength, 0.5)
		case rq.namesOrg(named):
			return AppliesOrg, strength
		case rq.namesPerson(named):
			return AppliesRelated, strength
		}
	} else {
		partial := false
		for _, run := range rq.runs {
			for _, t := range run {
				partial = partial || named[t]
			}
		}
		switch {
		case rq.namesOrg(named):
			return AppliesRequester, math.Max(strength, 0.5)
		case partial && whoW > 0 && matchW > 0:
			return AppliesRelated, strength
		}
	}
	if whoW > 0 {
		return AppliesOthers, 0
	}
	return AppliesGeneral, 0
}

// Read returns the exceptions and rows most relevant to a query or task
// description. Exceptions are ranked directly, across all rows, by
// keyword relevance; when the query names a person or organization that
// exceptions apply to, those come first and exceptions that apply to
// other people are set apart. Rows are ranked by their key, summary and
// exceptions, with broad rows (many facts) discounted. An empty query
// returns the most recently updated rows and newest exceptions.
func Read(st *store.FactStore, query string, opt ReadOptions) (*Result, error) {
	if opt.Limit <= 0 {
		opt.Limit = 5
	}
	if opt.MaxExceptions <= 0 {
		opt.MaxExceptions = 25
	}
	res := &Result{Omitted: map[string]int{}}
	ok, err := st.HasView()
	if err != nil || !ok {
		return res, err
	}
	// A view built before exceptions had a keyword index gets one here,
	// backfilled from its exceptions.
	if ok, err := st.HasViewSearch(); err != nil {
		return nil, err
	} else if !ok {
		if err := st.EnsureView(); err != nil {
			return nil, err
		}
	}
	rows, err := st.ViewRows(opt.Project)
	if err != nil {
		return nil, err
	}
	empty := strings.TrimSpace(query) == ""

	// Keyword relevance of each exception, 0..1.
	rel := map[int64]float64{}
	if !empty {
		if toks := llm.FilterQueryTokens(query); len(toks) > 0 {
			quoted := make([]string, len(toks))
			for i, t := range toks {
				quoted[i] = `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
			}
			raw, err := st.SearchViewExceptions(strings.Join(quoted, " OR "), opt.Project, 5000)
			if err != nil {
				return nil, err
			}
			best := 0.0
			for _, s := range raw {
				best = math.Max(best, s)
			}
			for id, s := range raw {
				if best > 0 {
					rel[id] = s / best
				}
			}
		}
	}

	ix := newWhoIndex(rows)
	var rq requester
	if !empty {
		rq = ix.requester(query)
		ix.classify(&rq)
	}
	for i, run := range rq.runs {
		var ws []string
		for _, t := range run {
			if w := rq.words[t]; !contains(ws, w) {
				ws = append(ws, w)
			}
		}
		res.Requester = append(res.Requester, strings.Join(ws, " "))
		if rq.org[i] {
			res.Org = append(res.Org, strings.Join(ws, " "))
		}
	}

	groups := map[string][]ExceptionHit{}
	rowRel := map[[2]string]float64{}
	rowReq := map[[2]string]bool{}
	for _, r := range rows {
		k := [2]string{r.Project, r.Key}
		r0 := r.Key
		keyRel := 0.0
		if !empty {
			keyRel = llm.ScoreRelevanceSimple(query, keyWords(r.Key))
		}
		for _, e := range r.Exceptions {
			h := ExceptionHit{ViewException: e, Project: r.Project, Key: r.Key}
			h.Applies, h.Score = AppliesGeneral, 0
			if empty {
				h.Score = float64(e.Timestamp.Unix())
				groups[h.Applies] = append(groups[h.Applies], h)
				continue
			}
			var strength float64
			h.Applies, strength = ix.applicability(e, rq)
			r := rel[e.ID]
			rowRel[k] = math.Max(rowRel[k], r)
			switch h.Applies {
			case AppliesRequester, AppliesOrg, AppliesRelated:
				rowReq[k] = rowReq[k] || h.Applies == AppliesRequester
				h.Score = r + 0.2*keyRel + 0.5*strength + standing(e.Text) + scoped(r0, rq, keyRel)
			default:
				if r == 0 && keyRel == 0 {
					continue
				}
				h.Score = r + 0.2*keyRel + standing(e.Text)
			}
			groups[h.Applies] = append(groups[h.Applies], h)
		}
	}
	caps := map[string]int{
		AppliesRequester: opt.MaxExceptions,
		AppliesOrg:       (opt.MaxExceptions + 1) / 2,
		AppliesRelated:   (opt.MaxExceptions + 2) / 3,
		AppliesGeneral:   opt.MaxExceptions,
		AppliesOthers:    (opt.MaxExceptions + 2) / 3,
	}
	if len(rq.runs) == 0 {
		// Every exception is general: that group gets the space the
		// requester's would have.
		caps[AppliesGeneral] *= 2
	}
	for _, g := range []string{AppliesRequester, AppliesOrg, AppliesRelated, AppliesGeneral, AppliesOthers} {
		ex := groups[g]
		sortHits(ex)
		if !empty {
			ex = collapse(ex, 4*caps[g])
		}
		if len(ex) > caps[g] {
			res.Omitted[g] = len(ex) - caps[g]
			ex = ex[:caps[g]]
		}
		res.Exceptions = append(res.Exceptions, ex...)
	}

	for _, r := range rows {
		if strings.HasPrefix(r.Key, "lesson:") {
			if strings.TrimSpace(r.Summary) != "" {
				r.Exceptions = nil
				var checks []string
				checks, r.Summary = splitChecklist(r.Summary)
				res.Checklist = append(res.Checklist, checks...)
				res.Lessons = append(res.Lessons, r)
			}
			continue
		}
		h := Hit{Row: r}
		h.Row.Exceptions = nil
		if empty {
			h.Score = float64(r.UpdatedAt.Unix())
		} else {
			k := [2]string{r.Project, r.Key}
			var b strings.Builder
			b.WriteString(r.Summary)
			for _, n := range r.Pending {
				b.WriteString("\n" + n.Text)
			}
			s := 2*llm.ScoreRelevanceSimple(query, keyWords(r.Key)) + llm.ScoreRelevanceSimple(query, b.String()) + rowRel[k]
			if rowReq[k] {
				s += 0.5
			}
			// The requester's own person: row leads, their organization's
			// follows; another person's row, matched through a shared
			// word (a surname that is also the company's name), recedes.
			if kind, name, _ := strings.Cut(r.Key, ":"); rq.hasPerson() && kind == "person" {
				words := map[string]bool{}
				for _, t := range whoTokens(strings.ReplaceAll(name, "-", " ")) {
					words[t] = true
				}
				if ix.own(rq, words) {
					s += 1
				} else {
					s /= 2
				}
			} else if kind == "org" && len(rq.runs) > 0 {
				words := map[string]bool{}
				for _, t := range whoTokens(strings.ReplaceAll(name, "-", " ")) {
					words[t] = true
				}
				if rq.namesOrg(words) {
					s += 0.5
				}
			}
			if s <= 0 {
				continue
			}
			// A broad row (thousands of facts, a global scope) matches
			// every task a little; discount it so specific rows lead.
			h.Score = s / (1 + math.Log10(1+float64(r.Sources)/50))
		}
		res.Rows = append(res.Rows, h)
	}
	sort.SliceStable(res.Rows, func(i, j int) bool { return res.Rows[i].Score > res.Rows[j].Score })
	if len(res.Rows) > opt.Limit {
		res.Rows = res.Rows[:opt.Limit]
	}
	return res, nil
}

// scoped adjusts the score of a requester's rule by the row it was
// stated on: a rule on the requester's organization's own row (a
// project: or org: row named like it) is theirs for this kind of work;
// a rule on another project's row, one the query doesn't name, was
// scoped to that project and applies here less.
func scoped(key string, rq requester, keyRel float64) float64 {
	kind, name, _ := strings.Cut(key, ":")
	if kind == "scope" && name != "global" {
		// A rule about one kind of artifact (docstrings, CSV exports)
		// is a standing convention, not a remark about one change.
		return 0.15
	}
	if kind != "project" && kind != "org" {
		return 0
	}
	words := map[string]bool{}
	for _, t := range whoTokens(strings.ReplaceAll(name, "-", " ")) {
		words[t] = true
	}
	switch {
	case rq.namesOrg(words):
		return 0.3
	case kind == "project" && keyRel == 0:
		return -0.15
	}
	return 0
}

func sortHits(ex []ExceptionHit) {
	sort.SliceStable(ex, func(a, b int) bool {
		if ex[a].Score != ex[b].Score {
			return ex[a].Score > ex[b].Score
		}
		return ex[a].Timestamp.After(ex[b].Timestamp)
	})
}

var (
	standingRe = regexp.MustCompile(`(?i)\b(always|never|every|whenever|anything|any|all|going forward|from now on|for me|for us|by default)\b`)
	sessionRe  = regexp.MustCompile(`(?i)\b(let's|lets|let us|can you|could you|before we|once we|for now|this fix|this change|this bug|this issue|this test|right now|we|we're|we'll|we'd)\b`)
)

// standing favors an exception worded as a standing rule ("always",
// "every", "for anything you do for me") over a remark about the work
// at hand in one session ("let's run the tests before we commit"),
// which the view also keeps but which rarely decides a later task.
func standing(text string) float64 {
	s := 0.0
	if standingRe.MatchString(text) {
		s += 0.2
	}
	if sessionRe.MatchString(text) {
		s -= 0.2
	}
	return s
}

// collapse folds exceptions that say the same thing (most of their
// words shared, and the same literal values: prefixes, names in
// backticks, numbers) into the best-scored one, which carries the others'
// count and whom they apply to. A rule stated again and again is a
// standing one, so a fold lifts its score a little. Only the top limit
// hits are compared; the order is kept.
func collapse(ex []ExceptionHit, limit int) []ExceptionHit {
	if len(ex) > limit {
		ex = ex[:limit]
	}
	var out []ExceptionHit
	var sets []map[string]bool
	var lits []string
	for _, e := range ex {
		set := map[string]bool{}
		for _, t := range llm.FilterQueryTokens(e.Text) {
			set[llm.Stem(t)] = true
		}
		lit := literals(e.Text)
		folded := false
		for i, o := range sets {
			if lits[i] == lit && jaccard(set, o) >= 0.6 {
				out[i].Also++
				if e.Who != "" && e.Who != out[i].Who && len(out[i].AlsoWho) < 3 && !contains(out[i].AlsoWho, e.Who) {
					out[i].AlsoWho = append(out[i].AlsoWho, e.Who)
				}
				folded = true
				break
			}
		}
		if !folded {
			out = append(out, e)
			sets = append(sets, set)
			lits = append(lits, lit)
		}
	}
	for i := range out {
		if out[i].Also > 0 {
			out[i].Score += 0.1 * math.Log2(1+float64(out[i].Also))
		}
	}
	sortHits(out)
	return out
}

var literalRe = regexp.MustCompile("`[^`]+`|\\b[A-Z]{2,}_?\\b|\\b\\w*[0-9_]\\w*\\b")

// literals returns the concrete values a text states, sorted, so two
// rules that differ only in a value ("prefix with ABC_" and "prefix
// with XYZ_") are not folded together.
func literals(text string) string {
	var ls []string
	for _, l := range literalRe.FindAllString(text, -1) {
		ls = append(ls, strings.ToLower(strings.Trim(l, "`")))
	}
	sort.Strings(ls)
	return strings.Join(compact(ls), "\x00")
}

func compact(ss []string) []string {
	var out []string
	for i, s := range ss {
		if i == 0 || s != ss[i-1] {
			out = append(out, s)
		}
	}
	return out
}

func jaccard(a, b map[string]bool) float64 {
	if len(a) == 0 || len(b) == 0 {
		return 0
	}
	n := 0
	for t := range a {
		if b[t] {
			n++
		}
	}
	return float64(n) / float64(len(a)+len(b)-n)
}

func contains(ss []string, s string) bool {
	for _, x := range ss {
		if x == s {
			return true
		}
	}
	return false
}

// rank orders the applicability groups by precedence.
var rank = map[string]int{AppliesRequester: 0, AppliesOrg: 1, AppliesRelated: 2, AppliesGeneral: 3, AppliesOthers: 4}

// PrecedenceNotes say, per applicability group, which rules win when
// rules conflict: the requester's own, then their organization's, then
// general ones.
var PrecedenceNotes = map[string]string{
	AppliesRequester: "Stated by or for the person this task is for. These take precedence over everything else here.",
	AppliesOrg:       "Stated for the requester's organization or by a colleague there. The requester's own rules take precedence; these take precedence over general ones.",
	AppliesRelated:   "Stated for someone sharing only part of the requester's names, often another person with the same first name. The rules above take precedence.",
	AppliesGeneral:   "Stated for no one in particular, or by the user themself. The requester's and their organization's rules take precedence.",
	AppliesOthers:    "Stated by or for other people or organizations. They don't apply to this task's requester; where they conflict with the above, ignore them.",
}

// FormatOptions bound Format's output. Zero values mean no bound.
type FormatOptions struct {
	MaxLines int
	MaxBytes int
	// MaxSummary clips each row's summary to this many bytes. Default
	// 1500; negative means no clip.
	MaxSummary int
}

// Format renders a Result for an agent to read before it falls back to
// normal retrieval: the requester's exceptions first, then general
// ones, then the rows, then exceptions that apply to other people. With
// a bound, it stops at the last line that fits, so what is cut is the
// least decisive content.
func Format(res *Result, opt FormatOptions) string {
	if res == nil || (len(res.Rows) == 0 && len(res.Exceptions) == 0 && len(res.Lessons) == 0 && len(res.Checklist) == 0) {
		return "No view rows match.\n"
	}
	if opt.MaxSummary == 0 {
		opt.MaxSummary = 1500
	}
	var lines []string
	add := func(s string) { lines = append(lines, strings.Split(strings.TrimRight(s, "\n"), "\n")...) }
	by := map[string][]ExceptionHit{}
	for _, e := range res.Exceptions {
		by[e.Applies] = append(by[e.Applies], e)
	}
	section := func(group, title, note string, showWho bool) {
		ex := by[group]
		if len(ex) == 0 {
			return
		}
		if len(lines) > 0 {
			add("")
		}
		add("## " + title)
		if note != "" {
			add(note)
		}
		for _, e := range ex {
			add("- " + exceptionLine(e, showWho))
		}
		if n := res.Omitted[group]; n > 0 {
			add(fmt.Sprintf("- … %d more", n))
		}
	}
	if len(res.Checklist) > 0 {
		add("## " + ChecklistTitle)
		add("Standing rules past sessions enforced on finished work. Before you end, verify each that applies to what you deliver.")
		for _, c := range res.Checklist {
			add("- [ ] " + c)
		}
		add("")
	}
	for _, r := range res.Lessons {
		if strings.TrimSpace(r.Summary) == "" {
			continue
		}
		add("## Lessons across past sessions (" + r.Key + ")")
		add(strings.TrimSpace(r.Summary))
		add("")
	}
	if len(res.Requester) > 0 {
		section(AppliesRequester, "Applies to the requester ("+strings.Join(res.Requester, ", ")+"): takes precedence",
			PrecedenceNotes[AppliesRequester], true)
		section(AppliesOrg, "Applies to the requester's organization ("+strings.Join(res.Org, ", ")+")",
			PrecedenceNotes[AppliesOrg], true)
		section(AppliesRelated, "Partly matches the requester", PrecedenceNotes[AppliesRelated], true)
		section(AppliesGeneral, "General exceptions relevant to this task", PrecedenceNotes[AppliesGeneral], true)
	} else {
		section(AppliesGeneral, "Exceptions relevant to this task",
			"Verbatim rules, preferences and decisions. Follow these over the summaries below; one that names a person or organization applies only to them.", true)
	}
	if len(res.Rows) > 0 {
		if len(lines) > 0 {
			add("")
		}
		add("## Rows")
		for _, h := range res.Rows {
			r := h.Row
			head := "### " + r.Key
			if r.Project != "" {
				head += "  (project " + r.Project + ")"
			}
			head += fmt.Sprintf("  [%d facts", r.Sources)
			if r.Stale {
				head += ", stale: a source was deleted"
			}
			add(head + "]")
			if s := strings.TrimSpace(r.Summary); s != "" {
				if opt.MaxSummary > 0 && len(s) > opt.MaxSummary {
					s = clipRunes(s, opt.MaxSummary) + " …"
				}
				add(s)
			}
			if len(r.Pending) > 0 {
				add("Not yet merged:")
				for i, n := range r.Pending {
					if i == 3 {
						add(fmt.Sprintf("- … %d more notes", len(r.Pending)-3))
						break
					}
					add("- " + clipRunes(strings.ReplaceAll(strings.TrimSpace(n.Text), "\n", " "), 400))
				}
			}
		}
	}
	if len(res.Requester) > 0 {
		section(AppliesOthers, "Applies to others, not the requester", PrecedenceNotes[AppliesOthers], true)
	}
	return bound(lines, opt)
}

func exceptionLine(e ExceptionHit, showWho bool) string {
	var meta []string
	if showWho && e.Who != "" {
		meta = append(meta, "for "+e.Who)
	}
	if e.Kind != "" {
		meta = append(meta, e.Kind)
	}
	meta = append(meta, e.Key)
	if !e.Timestamp.IsZero() {
		meta = append(meta, e.Timestamp.UTC().Format("2006-01-02"))
	}
	if !e.Verbatim {
		meta = append(meta, "paraphrased")
	}
	if e.Also > 0 {
		also := fmt.Sprintf("stated %d more times", e.Also)
		if showWho && len(e.AlsoWho) > 0 {
			also += ", also for " + strings.Join(e.AlsoWho, "; ")
		}
		meta = append(meta, also)
	}
	return fmt.Sprintf("%q (%s)", strings.TrimSpace(e.Text), strings.Join(meta, "; "))
}

func clipRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	return s[:n]
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// bound joins lines, keeping only those that fit in opt's bounds.
func bound(lines []string, opt FormatOptions) string {
	var b strings.Builder
	for i, l := range lines {
		if opt.MaxLines > 0 && i+1 > opt.MaxLines {
			break
		}
		if opt.MaxBytes > 0 && b.Len()+len(l)+1 > opt.MaxBytes {
			break
		}
		b.WriteString(l + "\n")
	}
	return b.String()
}
