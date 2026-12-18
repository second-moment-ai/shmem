package qa

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/rankterms"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

func clearRankingEnv(t *testing.T) {
	t.Helper()
	for _, e := range []string{RecencyPriorEnv, RerankEnv, IdentLinksEnv, SessionLinksEnv, ParentLinksEnv, FoldRepeatsEnv} {
		t.Setenv(e, "")
	}
}

func TestRankingDefaultsOnAndOff(t *testing.T) {
	clearRankingEnv(t)
	r := rankingFromEnv()
	want := "recency_prior=6h0m0s rerank=300:0.5:150:0.25 ident_links=off session_links=10 parent_links=off fold_repeats=on"
	if got := r.String(); got != want {
		t.Errorf("defaults = %q, want %q", got, want)
	}
	// Identifier links are off by default; "on" gives their default values.
	t.Setenv(IdentLinksEnv, "on")
	if r = rankingFromEnv(); r.IdentLinks == nil || r.IdentLinks.NoIdents ||
		!strings.Contains(r.String(), "ident_links=20:20:0.25:20 session_links=10") {
		t.Errorf("ident links on = %s, want 20:20:0.25:20 with session links", r)
	}
	for _, e := range []string{RecencyPriorEnv, RerankEnv, IdentLinksEnv, SessionLinksEnv, ParentLinksEnv, FoldRepeatsEnv} {
		t.Setenv(e, "off")
	}
	r = rankingFromEnv()
	want = "recency_prior=off rerank=off ident_links=off session_links=off parent_links=off fold_repeats=off"
	if got := r.String(); got != want {
		t.Errorf("all off = %q, want %q", got, want)
	}
	t.Setenv(RecencyPriorEnv, "24h")
	t.Setenv(RerankEnv, "100:1:50:0")
	t.Setenv(IdentLinksEnv, "10:5:0.5:3")
	t.Setenv(SessionLinksEnv, "7")
	t.Setenv(ParentLinksEnv, "on")
	r = rankingFromEnv()
	if r.RecencyHalfLife != 24*time.Hour || *r.Rerank != (Rerank{N: 100, BM25: 1, PriorScale: 50}) ||
		*r.IdentLinks != (IdentLinks{Seeds: 10, MaxDF: 5, Alpha: 0.5, Cap: 3, Span: 7, Parents: true}) ||
		!strings.Contains(r.String(), "parent_links=on") {
		t.Errorf("overrides = %s", r)
	}
	// "on" is the default span.
	t.Setenv(SessionLinksEnv, "on")
	if r = rankingFromEnv(); r.IdentLinks.Span != defaultSessionSpan || !strings.Contains(r.String(), "session_links=10") {
		t.Errorf("session links on = %s, want span %d", r, defaultSessionSpan)
	}
	// Identifier links off keeps the session and parent links, at the
	// stage's defaults; all three off turns the stage off.
	t.Setenv(IdentLinksEnv, "off")
	if r = rankingFromEnv(); r.IdentLinks == nil || !r.IdentLinks.NoIdents ||
		!strings.Contains(r.String(), "ident_links=off session_links=10 parent_links=on") {
		t.Errorf("ident links off = %s, want session and parent links still on", r)
	}
	t.Setenv(SessionLinksEnv, "off")
	t.Setenv(ParentLinksEnv, "off")
	if r = rankingFromEnv(); r.IdentLinks != nil {
		t.Errorf("all links off = %s, want the stage off", r)
	}
}

// Same-session links are on by default, at a span of 10; parent links
// are off.
func TestRankingSessionLinksDefaultSpan(t *testing.T) {
	clearRankingEnv(t)
	r := rankingFromEnv()
	if r.IdentLinks == nil || r.IdentLinks.Span != 10 || r.IdentLinks.Parents {
		t.Fatalf("unset = %s, want session links at span 10 and parent links off", r)
	}
	// With identifier links off (their default) too, the stage is off.
	t.Setenv(SessionLinksEnv, "off")
	if r = rankingFromEnv(); r.IdentLinks != nil {
		t.Errorf("%s=off = %s, want the link stage off", SessionLinksEnv, r)
	}
	t.Setenv(IdentLinksEnv, "on")
	if r = rankingFromEnv(); r.IdentLinks == nil || r.IdentLinks.Span != 0 {
		t.Errorf("%s=off with identifier links on = %s, want session links off", SessionLinksEnv, r)
	}
}

func TestParseSessionSpan(t *testing.T) {
	for v, want := range map[string]int{
		"off": 0, "OFF": 0, " off ": 0, "0": 0, " 0 ": 0, "00": 0,
		"": defaultSessionSpan, " ": defaultSessionSpan,
		"on": defaultSessionSpan, "On": defaultSessionSpan,
		"1": 1, "10": 10, " 25 ": 25, "100": 100,
	} {
		if got, err := ParseSessionSpan(v); err != nil || got != want {
			t.Errorf("ParseSessionSpan(%q) = %d, %v; want %d", v, got, err, want)
		}
	}
	for _, v := range []string{"-1", "101", "2.5", "1e1", "soon", "10:2"} {
		if got, err := ParseSessionSpan(v); err == nil {
			t.Errorf("ParseSessionSpan(%q) = %d, want an error", v, got)
		}
	}
}

// The session and parent link settings are read, and an invalid value
// warns, even when identifier links, which they ride on, are off.
func TestRankingInvalidLinkEnvWarnsWithIdentLinksOff(t *testing.T) {
	var stderr bytes.Buffer
	warn.SetOutput(&stderr)
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
	for _, c := range []struct{ env, val string }{
		{SessionLinksEnv, "soon"},
		{ParentLinksEnv, "maybe"},
	} {
		stderr.Reset()
		warn.Reset()
		clearRankingEnv(t)
		t.Setenv(IdentLinksEnv, "off")
		t.Setenv(c.env, c.val)
		if got := rankingFromEnv(); got.IdentLinks.String() != settingOff {
			t.Errorf("%s=%q: identifier links = %s, want off", c.env, c.val, got.IdentLinks)
		}
		if !strings.Contains(stderr.String(), c.env) {
			t.Errorf("%s=%q: stderr = %q, want a warning naming it", c.env, c.val, stderr.String())
		}
	}
}

// An invalid value warns and keeps that stage's default rather than
// turning it off silently.
func TestRankingInvalidEnvWarns(t *testing.T) {
	clearRankingEnv(t)
	var stderr bytes.Buffer
	warn.SetOutput(&stderr)
	warn.Reset()
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
	for _, c := range []struct{ env, val string }{
		{RecencyPriorEnv, "soon"},
		{RerankEnv, "1:2:3"},
		{RerankEnv, "300:0.5:0:0.25"},
		{RerankEnv, "1.5:0.5:150:0.25"},
		{IdentLinksEnv, "20:1:0.25:20"},
		{IdentLinksEnv, "20:20:NaN:20"},
		{IdentLinksEnv, "20:65:0.25:20"},
		{SessionLinksEnv, "-0.5"},
		{SessionLinksEnv, "101"},
		{SessionLinksEnv, "2.5"},
		{SessionLinksEnv, "soon"},
		{SessionLinksEnv, "-3"},
		{ParentLinksEnv, "maybe"},
		{ParentLinksEnv, "1"},
		{FoldRepeatsEnv, "maybe"},
	} {
		stderr.Reset()
		warn.Reset()
		clearRankingEnv(t)
		t.Setenv(c.env, c.val)
		links := defaultIdentLinks
		links.NoIdents = true           // identifier links off by default
		links.Span = defaultSessionSpan // parent links off
		if got := rankingFromEnv(); got.String() != (Ranking{
			RecencyHalfLife: defaultRecencyHalfLife, Rerank: &defaultRerank, IdentLinks: &links,
			FoldRepeats: true,
		}).String() {
			t.Errorf("%s=%q: got %s, want the defaults", c.env, c.val, got)
		}
		if !strings.Contains(stderr.String(), c.env) {
			t.Errorf("%s=%q: stderr = %q, want a warning naming it", c.env, c.val, stderr.String())
		}
	}
}

func TestDetectRecentWork(t *testing.T) {
	for q, want := range map[string]bool{
		"What was the last thing we worked on in this directory?": true,
		"what was the last test that failed":                      true,
		"what was the lasting effect of the change":               false,
		"when did we last touch the parser":                       false,
	} {
		if got := DetectRecentWork(q); got != want {
			t.Errorf("DetectRecentWork(%q) = %v, want %v", q, got, want)
		}
	}
}

func fact(id, content string) types.Fact {
	return types.Fact{ID: types.FactID(id), Content: content, Metadata: map[string]string{}}
}

func ids(facts []types.Fact) []string {
	out := make([]string, len(facts))
	for i, f := range facts {
		out[i] = string(f.ID)
	}
	return out
}

func TestFoldRepeats(t *testing.T) {
	t0 := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	at := func(id, content string, d time.Duration) types.Fact {
		f := fact(id, content)
		f.Timestamp = t0.Add(d)
		return f
	}
	day := 24 * time.Hour
	in := []types.Fact{
		// Captured twice minutes apart, differing in case and spacing:
		// one fact, the newer copy kept in the older one's higher place.
		at("cap-old", "Ran go test ./...   ok", 0),
		at("eq", "if err == nil { return }", 0),
		at("neq", "if err != nil { return }", 0),
		at("neg", "balance is -100", 0),
		at("pos", "balance is 100", 0),
		at("gt", "x > y", 0),
		at("lt", "x < y", 0),
		at("ab", "alpha then beta", 0),
		at("ba", "beta then alpha", 0),
		at("cap-new", "ran go test ./... OK", 5*time.Minute),
		// The same text on four days: four events, all kept.
		at("d1", "deploy failed", 0),
		at("d2", "deploy failed", day),
		at("d3", "deploy failed", 2*day),
		at("d4", "deploy failed", 3*day),
		// A third copy of the first fact, a day later: its own event.
		at("cap-later", "ran go test ./... ok", day),
	}
	want := []string{"cap-new", "eq", "neq", "neg", "pos", "gt", "lt", "ab", "ba", "d1", "d2", "d3", "d4", "cap-later"}
	if got := ids(foldRepeats(in)); !slices.Equal(got, want) {
		t.Errorf("foldRepeats = %v\nwant %v", got, want)
	}
	// Of copies with no order in time, the highest-ranked stays.
	same := []types.Fact{at("first", "same note", 0), at("second", "same note", 0)}
	if got := ids(foldRepeats(same)); !slices.Equal(got, []string{"first"}) {
		t.Errorf("same-time copies = %v, want [first]", got)
	}
	if got := ids(foldRepeats(in[:1])); !slices.Equal(got, []string{"cap-old"}) {
		t.Errorf("one fact = %v", got)
	}
}

// The reranker rescores the top N: a fact that matches the question's
// rare words climbs, a long fact pays for its length, and facts below N
// keep their places.
func TestRerankApply(t *testing.T) {
	st := store.TermStats{Docs: 1000, AvgWords: 8, DF: map[string]int64{"zebracorn": 2, "deploy": 900}}
	facts := []types.Fact{
		fact("deploy-1", "deploy deploy deploy notes"),
		fact("deploy-2", "deploy checklist for the week"),
		fact("zebra", "the zebracorn handler failed"),
		fact("tail", "the zebracorn handler failed again"),
	}
	r := &Rerank{N: 3, BM25: 0.5, PriorScale: 150}
	if bm25(st, []string{"zebracorn", "deploy"}, facts[2].Content) <= bm25(st, []string{"zebracorn", "deploy"}, facts[0].Content) {
		t.Fatal("a rare word should outweigh a common one repeated")
	}
	got := ids(r.applyWith(st, "zebracorn deploy", facts, nil, 0, nil))
	if !slices.Equal(got, []string{"zebra", "deploy-1", "deploy-2", "tail"}) {
		t.Errorf("rerank = %v, want the rare match first and the tail unchanged", got)
	}

	// Facts no index matched (full-scan padding) keep their places and
	// are not scored: the short padded fact must not climb over a match.
	padded := []types.Fact{
		fact("deploy-1", "deploy deploy deploy notes"),
		fact("pad", "lunch"),
		fact("zebra", "the zebracorn handler failed"),
	}
	pr := &Rerank{N: 3, BM25: 0.5, PriorScale: 150, Len: 0.25}
	if got := ids(pr.applyWith(st, "zebracorn deploy", padded, map[types.FactID]bool{"pad": true}, 0, nil)); !slices.Equal(got, []string{"zebra", "pad", "deploy-1"}) {
		t.Errorf("rerank with padding = %v, want the matches rescored around the padded fact", got)
	}
	if got := ids(pr.applyWith(st, "zebracorn deploy", padded, map[types.FactID]bool{"pad": true, "zebra": true}, 0, nil)); !slices.Equal(got, ids(padded)) {
		t.Errorf("one match = %v, want the order kept", got)
	}

	long := []types.Fact{
		fact("long", strings.Repeat("filler words here ", 2000)),
		fact("short", "short note"),
	}
	lr := &Rerank{N: 2, Len: 0.25, PriorScale: 150}
	if got := ids(lr.applyWith(st, "anything", long, nil, 0, nil)); !slices.Equal(got, []string{"short", "long"}) {
		t.Errorf("length penalty = %v, want the short fact first", got)
	}
	// Cut to the size limit, the two cost much the same and the prior
	// keeps its order.
	if got := ids(lr.applyWith(st, "anything", long, nil, 10, nil)); !slices.Equal(got, []string{"long", "short"}) {
		t.Errorf("length penalty under a size limit = %v, want the order kept", got)
	}
}

// fakeIdents is an identStore over facts held in memory, indexed the way
// the store indexes them. order is also capture order, for sessions.
type fakeIdents struct {
	facts map[types.FactID]types.Fact
	order []types.FactID
	// sessionCalls counts SessionNeighbors calls.
	sessionCalls int
	// parentCalls counts MessageRelatives calls.
	parentCalls int
}

// MessageRelatives reads a fact's parent from its "parent" metadata (a
// fact id); a fact with neither a parent nor children has no node.
func (f *fakeIdents) MessageRelatives(ids []types.FactID, maxChildren int) (map[types.FactID][]types.FactID, error) {
	f.parentCalls++
	out := map[types.FactID][]types.FactID{}
	for _, id := range ids {
		var rel []types.FactID
		if p := f.facts[id].Metadata["parent"]; p != "" {
			if _, ok := f.facts[types.FactID(p)]; ok {
				rel = append(rel, types.FactID(p))
			}
		}
		kids := 0
		for _, o := range f.order {
			if kids < maxChildren && f.facts[o].Metadata["parent"] == string(id) {
				rel = append(rel, o)
				kids++
			}
		}
		if len(rel) > 0 {
			out[id] = rel
		}
	}
	return out, nil
}

// SessionNeighbors reads session_id from metadata, as fact_session does.
func (f *fakeIdents) SessionNeighbors(ids []types.FactID, span int) (map[types.FactID][]types.FactID, error) {
	f.sessionCalls++
	out := map[types.FactID][]types.FactID{}
	for _, id := range ids {
		sess := f.facts[id].Metadata["session_id"]
		if sess == "" {
			continue
		}
		var in []types.FactID
		at := -1
		for _, o := range f.order {
			if f.facts[o].Metadata["session_id"] == sess {
				if o == id {
					at = len(in)
				}
				in = append(in, o)
			}
		}
		var near []types.FactID
		for i := max(0, at-span); i < min(len(in), at+span+1); i++ {
			if i != at {
				near = append(near, in[i])
			}
		}
		out[id] = near
	}
	return out, nil
}

func newFakeIdents(fs ...types.Fact) *fakeIdents {
	f := &fakeIdents{facts: map[types.FactID]types.Fact{}}
	for _, x := range fs {
		f.facts[x.ID] = x
		f.order = append(f.order, x.ID)
	}
	return f
}

func (f *fakeIdents) IdentFacts(ident string, limit int) ([]types.FactID, bool, error) {
	var out []types.FactID
	for _, id := range f.order {
		if len(out) == limit {
			break
		}
		if slices.Contains(rankterms.IndexKeys(f.facts[id].Content), ident) {
			out = append(out, id)
		}
	}
	return out, false, nil
}

func (f *fakeIdents) GetMany(ids []types.FactID) ([]types.Fact, error) {
	var out []types.Fact
	for _, id := range ids {
		out = append(out, f.facts[id])
	}
	return out, nil
}

func TestIdentLinksPropagate(t *testing.T) {
	seed := fact("seed", "the fix is in internal/qa/rerank.go and uses common_name")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	below := fact("below", "reviewed internal/qa/rerank.go")
	ranked = append(ranked, below)
	outside := fact("outside", "rerank.go benchmark: /src/internal/qa/rerank.go took 14ms")
	hidden := fact("hidden", "secret notes on internal/qa/rerank.go")
	event := types.Fact{ID: "event", Content: "shared internal/qa/rerank.go", Metadata: map[string]string{"kind": "share-event"}}
	all := append(append([]types.Fact{}, ranked...), outside, hidden, event)
	for i := range 5 {
		all = append(all, fact(fmt.Sprintf("common%d", i), "common_name again"))
	}
	s := newFakeIdents(all...)
	keep := func(f types.Fact) bool { return f.ID != "hidden" }

	// Budget 6: "below" (rank 6) gains a link and enters; the outside
	// fact gains the same link but has no rank score of its own.
	l := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 0.25, Cap: 5}
	got, entered := l.propagate(s, ranked, nil, 6, keep, nil)
	if len(got) != 6 {
		t.Fatalf("propagate kept %d facts, want the budget of 6", len(got))
	}
	if !slices.Contains(ids(got), "below") || slices.Contains(ids(got), "r4") {
		t.Errorf("propagate = %v, want below in and r4 out", ids(got))
	}
	if !slices.Equal(entered, []types.FactID{"below"}) {
		t.Errorf("entered = %v, want [below]", entered)
	}
	// common_name is in 6 facts, more than MaxDF (5): it links nothing.
	for _, f := range got {
		if strings.HasPrefix(string(f.ID), "common") {
			t.Errorf("a common identifier linked %s", f.ID)
		}
	}

	// With a strong enough link the outside fact enters too, but never a
	// filtered or bookkeeping one, and never more than Cap.
	strong := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5}
	got, entered = strong.propagate(s, ranked, nil, 6, keep, nil)
	if !slices.Contains(ids(got), "outside") || slices.Contains(ids(got), "hidden") || slices.Contains(ids(got), "event") {
		t.Errorf("strong links = %v, want outside in, hidden and event out", ids(got))
	}
	capped := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 1}
	if _, entered = capped.propagate(s, ranked, nil, 6, keep, nil); len(entered) != 1 {
		t.Errorf("Cap 1 let %d facts in", len(entered))
	}

	// A seed that full-scan recall padded in matched nothing in the
	// question, so it passes no score along its identifiers.
	if got, entered = l.propagate(s, ranked, map[types.FactID]bool{"seed": true}, 6, keep, nil); len(entered) != 0 {
		t.Errorf("a padded seed linked %v in: %v", entered, ids(got))
	}
}

func sessFact(id, content, session string) types.Fact {
	f := fact(id, content)
	if session != "" {
		f.Metadata = map[string]string{"session_id": session}
	}
	return f
}

// A session-linked fact's share is scaled by the question's downweight,
// so tool captures and harness boilerplate next to a seed in its session
// get the demotion recall gives them, whether they come from outside the
// ranking or from below the cut.
func TestLinksApplyDownweight(t *testing.T) {
	t.Setenv("SHMEM_QA_DOWNWEIGHT", "")
	seed := sessFact("seed", "the seed fact", "S")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	below := sessFact("below", "[Read] internal/qa/qa.go", "S")
	ranked = append(ranked, below) // rank 6, below a budget of 6
	tool := sessFact("tool", "[Bash] ls -la", "S")
	tool.Source = types.SourceTool
	boiler := sessFact("boiler", "<system-reminder> the harness says </system-reminder>", "S")
	plain := sessFact("plain", "we chose the second design", "S")
	all := append(append([]types.Fact{}, ranked...), tool, boiler, plain)
	s := newFakeIdents(all...)
	s.order = []types.FactID{"below", "tool", "seed", "boiler", "plain"}
	for _, f := range ranked[1:6] {
		s.order = append(s.order, f.ID)
	}
	weight := buildDownweight(QuestionDefault)
	if weight == nil {
		t.Fatal("downweight is off")
	}

	// Outside the ranking: a share of 2/60 lifts all three over r4 (1/65);
	// a quarter or a tenth of it lifts none of the demoted ones.
	l := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5, Span: 2}
	_, entered := l.propagate(s, ranked, nil, 6, nil, nil)
	if !slices.Contains(entered, "tool") || !slices.Contains(entered, "boiler") || !slices.Contains(entered, "plain") {
		t.Fatalf("without a weight, entered = %v, want tool, boiler and plain", entered)
	}
	_, entered = l.propagate(s, ranked, nil, 6, nil, weight)
	if slices.Contains(entered, "tool") || slices.Contains(entered, "boiler") {
		t.Errorf("demoted neighbours entered: %v", entered)
	}
	if !slices.Contains(entered, "plain") {
		t.Errorf("a substantive neighbour should still enter: %v", entered)
	}

	// Below the cut: "below" (rank 6, a tool capture) needs 1/66 + a/60 >
	// 1/65; a = 0.05 passes, a quarter of it does not.
	ls := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 0.05, Cap: 5, Span: 2}
	if _, entered = ls.propagate(s, ranked, nil, 6, nil, nil); !slices.Contains(entered, "below") {
		t.Fatalf("without a weight, below should enter: %v", entered)
	}
	if _, entered = ls.propagate(s, ranked, nil, 6, nil, weight); slices.Contains(entered, "below") {
		t.Errorf("a demoted fact below the cut entered on its full share: %v", entered)
	}
}

// A fact a seed links by identifier gets the full share whatever kind
// of fact it is: the downweight scales only what session and parent links
// pass. A tool capture next to the seed that also names the seed's file
// enters on the unscaled share, where a session link alone would give it a
// quarter.
func TestIdentLinksNotDownweighted(t *testing.T) {
	t.Setenv("SHMEM_QA_DOWNWEIGHT", "")
	weight := buildDownweight(QuestionDefault)
	if weight == nil {
		t.Fatal("downweight is off")
	}
	seed := sessFact("seed", "see internal/qa/rerank.go", "S")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	named := sessFact("named", "[Read] internal/qa/rerank.go", "S")
	named.Source = types.SourceTool
	ranked = append(ranked, named) // rank 6, below a budget of 6
	s := newFakeIdents(ranked...)
	s.order = []types.FactID{"named", "seed"}
	for _, f := range ranked[1:6] {
		s.order = append(s.order, f.ID)
	}

	// named: 1/66 + a/60 against r4's 1/65 needs a > 0.014 unscaled and
	// a > 0.056 at a quarter; a = 0.025 lifts it only unscaled.
	l := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 0.025, Cap: 5, Span: 2, Parents: true}
	if _, entered := l.propagate(s, ranked, nil, 6, nil, weight); !slices.Equal(entered, []types.FactID{"named"}) {
		t.Errorf("a tool capture linked by identifier and session entered %v, want [named] on the unscaled share", entered)
	}
	// Without the identifier, the session link alone passes a quarter.
	plain := sessFact("named", "[Read] a file with no shared name", "S")
	plain.Source = types.SourceTool
	s.facts["named"] = plain
	sessionOnly := slices.Clone(ranked)
	sessionOnly[6] = plain
	if _, entered := l.propagate(s, sessionOnly, nil, 6, nil, weight); len(entered) != 0 {
		t.Errorf("a tool capture linked by session alone entered on a full share: %v", entered)
	}
}

// With session and parent links off, the stage is the identifier links
// alone, exactly as they were before session and parent links existed
// (mainIdentPropagate): the downweight changes nothing, even on a fixture
// whose linked facts are tool captures and harness boilerplate, below the
// cut and outside the ranking, with session and parent data a lookup
// would find.
func TestIdentLinksAloneUnchanged(t *testing.T) {
	t.Setenv("SHMEM_QA_DOWNWEIGHT", "")
	weight := buildDownweight(QuestionDefault)
	if weight == nil {
		t.Fatal("downweight is off")
	}
	seed := sessFact("seed", "the fix is in internal/qa/rerank.go", "S")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, sessFact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i), "S"))
	}
	tool := func(id, content string) types.Fact {
		f := sessFact(id, content, "S")
		f.Source = types.SourceTool
		return f
	}
	belowTool := tool("belowTool", "[Read] internal/qa/rerank.go")
	belowBoiler := sessFact("belowBoiler", "<system-reminder> internal/qa/rerank.go was modified </system-reminder>", "S")
	ranked = append(ranked, belowTool, belowBoiler) // ranks 6 and 7
	outTool := tool("outTool", "[Bash] go test internal/qa/rerank.go")
	outBoiler := sessFact("outBoiler", "<system-reminder> internal/qa/rerank.go is open </system-reminder>", "S")
	// Session and parent neighbours of the seed that share no identifier.
	nearTool := tool("nearTool", "[Bash] ls -la")
	nearTool.Metadata["parent"] = "seed"
	nearBoiler := sessFact("nearBoiler", "<system-reminder> the harness says </system-reminder>", "S")
	all := append(append([]types.Fact{}, ranked...), outTool, outBoiler, nearTool, nearBoiler)
	s := newFakeIdents(all...)
	s.order = []types.FactID{"nearBoiler", "seed", "nearTool", "belowTool", "outTool"}
	for _, f := range all {
		if !slices.Contains(s.order, f.ID) {
			s.order = append(s.order, f.ID)
		}
	}
	keep := func(f types.Fact) bool { return true }

	for _, l := range []*IdentLinks{
		{Seeds: 1, MaxDF: 5, Alpha: 0.05, Cap: 5},
		{Seeds: 20, MaxDF: 20, Alpha: 0.25, Cap: 20},
		{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5},
		{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 1},
	} {
		for _, budget := range []int{4, 6, 7} {
			wantFacts, wantEntered := mainIdentPropagate(l, s, ranked, nil, budget, keep)
			s.sessionCalls, s.parentCalls = 0, 0
			got, entered := l.propagate(s, ranked, nil, budget, keep, weight)
			if !slices.Equal(ids(got), ids(wantFacts)) || !slices.Equal(entered, wantEntered) {
				t.Errorf("%v budget %d: propagate = %v entered %v, want %v entered %v as before",
					l, budget, ids(got), entered, ids(wantFacts), wantEntered)
			}
			if s.sessionCalls != 0 || s.parentCalls != 0 {
				t.Errorf("%v: ran %d session and %d parent lookups, want none", l, s.sessionCalls, s.parentCalls)
			}
		}
	}

	// The fixture is one where scaling identifier shares would show: with
	// a strong share, the tool capture and the boilerplate from outside
	// the ranking enter, as they always have, where a quarter and a tenth
	// of the share would leave them out.
	strong := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5}
	_, entered := strong.propagate(s, ranked, nil, 6, keep, weight)
	for _, id := range []types.FactID{"outTool", "outBoiler", "belowTool", "belowBoiler"} {
		if !slices.Contains(entered, id) {
			t.Errorf("identifier links entered %v, want %s among them", entered, id)
		}
	}
}

// mainIdentPropagate is IdentLinks.propagate as it was with identifier
// links only, before session and parent links: the reference
// TestIdentLinksAloneUnchanged holds the stage to when they are off.
func mainIdentPropagate(l *IdentLinks, s identStore, ranked []types.Fact, unmatched map[types.FactID]bool, budget int, keep func(types.Fact) bool) ([]types.Fact, []types.FactID) {
	if l == nil || s == nil || len(ranked) == 0 || budget <= 0 {
		return cutTo(ranked, budget), nil
	}
	type cand struct {
		fact types.Fact
		have bool // fact loaded
		rank int  // -1 when outside the ranking
		base float64
		got  float64
	}
	byID := make(map[types.FactID]*cand, len(ranked))
	order := make([]*cand, 0, len(ranked))
	for i, f := range ranked {
		c := &cand{fact: f, have: true, rank: i, base: 1 / (linkRankK + float64(i))}
		byID[f.ID] = c
		order = append(order, c)
	}
	hitsFor := map[string][]types.FactID{}
	for i := 0; i < min(l.Seeds, len(ranked)); i++ {
		seed := ranked[i]
		if unmatched[seed.ID] {
			// Full-scan padding matched nothing in the question: its
			// identifiers say nothing about what the question is after.
			continue
		}
		give := l.Alpha / (linkRankK + float64(i))
		linked := map[types.FactID]bool{seed.ID: true}
		for _, ident := range rankterms.Identifiers(seed.Content) {
			hits, ok := hitsFor[ident]
			if !ok {
				// One more than MaxDF tells a rare identifier from a
				// common one without reading every fact that has it.
				var common bool
				if hits, common, _ = s.IdentFacts(ident, l.MaxDF+1); common {
					hits = nil
				}
				hitsFor[ident] = hits
			}
			if len(hits) < 2 || len(hits) > l.MaxDF {
				continue
			}
			for _, id := range hits {
				if linked[id] {
					continue
				}
				linked[id] = true
				c, ok := byID[id]
				if !ok {
					c = &cand{rank: -1}
					byID[id] = c
					order = append(order, c)
				}
				c.got += give
			}
		}
	}

	// Load the outside facts, then check them.
	var need []types.FactID
	for id, c := range byID {
		if !c.have {
			need = append(need, id)
		}
	}
	if len(need) > 0 {
		slices.Sort(need)
		if loaded, err := s.GetMany(need); err == nil {
			for _, f := range loaded {
				byID[f.ID].fact, byID[f.ID].have = f, true
			}
		}
	}
	scored := order[:0:0]
	for _, c := range order {
		if !c.have {
			continue
		}
		if c.rank < 0 && (isBookkeeping(c.fact) || (keep != nil && !keep(c.fact))) {
			continue
		}
		scored = append(scored, c)
	}
	score := func(c *cand) float64 { return c.base + c.got }
	// Ties go to the ranking's order, then (outside facts) to the id, so
	// the result does not depend on the order links were found in.
	sort.SliceStable(scored, func(i, j int) bool {
		a, b := scored[i], scored[j]
		if sa, sb := score(a), score(b); sa != sb {
			return sa > sb
		}
		if (a.rank < 0) != (b.rank < 0) {
			return a.rank >= 0
		}
		if a.rank != b.rank {
			return a.rank < b.rank
		}
		return a.fact.ID < b.fact.ID
	})

	// Fill the budget, letting at most Cap facts in from below the cut;
	// the rest of those keep their own places behind it.
	var out []types.Fact
	var entered []types.FactID
	in := make(map[types.FactID]bool, budget)
	for _, c := range scored {
		if len(out) == budget {
			break
		}
		if c.rank < 0 || c.rank >= budget {
			if len(entered) >= l.Cap {
				continue
			}
			entered = append(entered, c.fact.ID)
		}
		in[c.fact.ID] = true
		out = append(out, c.fact)
	}
	for _, f := range ranked {
		if len(out) == budget {
			break
		}
		if !in[f.ID] {
			out = append(out, f)
		}
	}
	return out, entered
}

func TestSessionLinksPropagate(t *testing.T) {
	// Capture order: n1 n2 seed n3 n4 in session S, interleaved with
	// another session's facts; far is 3 places after the seed.
	seed := sessFact("seed", "the seed fact", "S")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	n1 := sessFact("n1", "two before", "S")
	ranked = append(ranked, n1) // rank 6, below a budget of 6
	n2 := sessFact("n2", "one before", "S")
	n3 := sessFact("n3", "one after", "S")
	hidden := sessFact("hidden", "two after, filtered out", "S")
	far := sessFact("far", "three after", "S")
	other := sessFact("other", "another session", "T")
	capture := []types.Fact{other, n1, n2, other, seed, n3, hidden, other, far}
	all := append(append([]types.Fact{}, ranked...), n2, n3, hidden, far, other)
	s := newFakeIdents(all...)
	s.order = nil
	seen := map[types.FactID]bool{}
	for _, f := range append(capture, all...) {
		if !seen[f.ID] {
			seen[f.ID] = true
			s.order = append(s.order, f.ID)
		}
	}
	keep := func(f types.Fact) bool { return f.ID != "hidden" }

	// Span 2 with a strong share: n1 (in the ranking), n2 and n3 (outside
	// it) enter; hidden is in span but filtered; far and the other
	// session are out of reach.
	l := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5, Span: 2}
	got, entered := l.propagate(s, ranked, nil, 6, keep, nil)
	if len(got) != 6 {
		t.Fatalf("propagate kept %d facts, want the budget of 6", len(got))
	}
	if !slices.Equal(slices.Sorted(slices.Values(entered)), []types.FactID{"n1", "n2", "n3"}) {
		t.Errorf("entered = %v, want n1, n2 and n3", entered)
	}
	for _, id := range []string{"hidden", "far", "other"} {
		if slices.Contains(ids(got), id) {
			t.Errorf("%s entered: %v", id, ids(got))
		}
	}

	// Span 1 reaches only the facts right next to the seed.
	l1 := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5, Span: 1}
	if _, entered = l1.propagate(s, ranked, nil, 6, keep, nil); !slices.Equal(slices.Sorted(slices.Values(entered)), []types.FactID{"n2", "n3"}) {
		t.Errorf("span 1 entered %v, want n2 and n3", entered)
	}
	// Cap bounds session entrants as it does identifier ones.
	lc := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 1, Span: 2}
	if _, entered = lc.propagate(s, ranked, nil, 6, keep, nil); len(entered) != 1 {
		t.Errorf("Cap 1 let %d facts in", len(entered))
	}
	// Span 0 is off: the session lookup is not run at all.
	l0 := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5}
	s.sessionCalls = 0
	if _, entered = l0.propagate(s, ranked, nil, 6, keep, nil); len(entered) != 0 {
		t.Errorf("span 0 linked %v", entered)
	}
	if s.sessionCalls != 0 {
		t.Errorf("span 0 ran %d session lookups, want none", s.sessionCalls)
	}
	// A padded seed passes nothing along its session either.
	if _, entered = l.propagate(s, ranked, map[types.FactID]bool{"seed": true}, 6, keep, nil); len(entered) != 0 {
		t.Errorf("a padded seed linked %v", entered)
	}
	// A seed with no session has no session links.
	bare := append([]types.Fact{fact("seed", "the seed fact")}, ranked[1:]...)
	s.facts["seed"] = bare[0]
	if _, entered = l.propagate(s, bare, nil, 6, keep, nil); len(entered) != 0 {
		t.Errorf("a seed without a session linked %v", entered)
	}
	s.facts["seed"] = seed

	// A fact linked both ways by one seed gets the seed's share once: with
	// a share that lifts a fact over r4 only if counted twice, n1 (rank 6)
	// stays out.
	idSeed := sessFact("seed", "see internal/qa/rerank.go", "S")
	idN1 := sessFact("n1", "two before, also internal/qa/rerank.go", "S")
	s.facts["seed"], s.facts["n1"] = idSeed, idN1
	both := slices.Clone(ranked)
	both[0], both[6] = idSeed, idN1
	// n1: 1/66 + a/60; r4 (rank 5): 1/65. Once: a = 0.012 falls short;
	// twice it would pass.
	lb := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 0.012, Cap: 5, Span: 2}
	if got, _ = lb.propagate(s, both, nil, 6, keep, nil); slices.Contains(ids(got), "n1") {
		t.Errorf("a fact linked by identifier and session was credited twice: %v", ids(got))
	}
	lb.Alpha = 0.025
	if got, _ = lb.propagate(s, both, nil, 6, keep, nil); !slices.Contains(ids(got), "n1") {
		t.Errorf("a share of 0.025 should lift n1: %v", ids(got))
	}
}

// End to end over a real store: a fact from the top fact's session,
// matching none of the question's words, enters the budget with session
// links on, and stays out with them off or when the caller's metadata
// filter excludes it.
func TestAsk_SessionLinksLift(t *testing.T) {
	clearRankingEnv(t)
	t.Setenv(RerankEnv, "off")
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	mk := func(id, content, session, project string, i int) types.Fact {
		meta := map[string]string{"project": project}
		if session != "" {
			meta["session_id"] = session
		}
		return types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: meta}
	}
	facts := []types.Fact{
		mk("top", "TOPFACT zebracorn deploy failed, zebracorn deploy", "s1", "p", 10),
		mk("next", "NEXTFACT the retry loop was the culprit", "s1", "p", 11),
		mk("x1", "X1FACT zebracorn deploy notes and zebracorn deploy plans", "", "p", 1),
		mk("x2", "X2FACT zebracorn deploy rollout checklist", "", "p", 2),
		mk("x3", "X3FACT zebracorn deploy dashboards", "", "p", 3),
		mk("x4", "X4FACT zebracorn deploy owners list", "", "p", 4),
		mk("x5", "X5FACT zebracorn deploy calendar for the quarter ahead", "", "p", 5),
	}
	q := "why did the zebracorn deploy fail?"
	markers := []string{"TOPFACT", "NEXTFACT", "X1FACT", "X2FACT", "X3FACT", "X4FACT", "X5FACT"}
	send := func(t *testing.T, facts []types.Fact, opts AskOptions) []string {
		t.Helper()
		p, capture := newTestPipeline(t, facts, "a retry loop")
		opts.MaxFactsExplicit = true
		if _, err := p.Ask(q, 6, nil, opts); err != nil {
			t.Fatal(err)
		}
		return promptOrder(capture.lastPrompt, markers...)
	}

	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "NEXTFACT") {
		t.Errorf("session links unset (on by default) sent %v, want NEXTFACT", got)
	}
	t.Setenv(SessionLinksEnv, "off")
	if got := send(t, facts, AskOptions{}); slices.Contains(got, "NEXTFACT") {
		t.Fatalf("session links off sent %v, want no NEXTFACT", got)
	}
	t.Setenv(SessionLinksEnv, "1")
	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "NEXTFACT") || len(got) != 6 {
		t.Errorf("session links on sent %v, want NEXTFACT within the budget of 6", got)
	}
	t.Setenv(SessionLinksEnv, "on")
	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "NEXTFACT") {
		t.Errorf("session links on (default span) sent %v, want NEXTFACT", got)
	}
	// Still on with identifier links off.
	t.Setenv(IdentLinksEnv, "off")
	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "NEXTFACT") {
		t.Errorf("identifier links off, session links on sent %v, want NEXTFACT", got)
	}
	t.Setenv(IdentLinksEnv, "")
	t.Setenv(SessionLinksEnv, "1")
	// The same fact in another project is not linked into a project-scoped
	// answer.
	moved := slices.Clone(facts)
	moved[1] = mk("next", "NEXTFACT the retry loop was the culprit", "s1", "q", 11)
	if got := send(t, moved, AskOptions{Meta: types.MetaFilter{"project": {"p"}}}); slices.Contains(got, "NEXTFACT") {
		t.Errorf("a fact outside the project was linked in: %v", got)
	}
	// Without a session the top fact links nothing by session.
	bare := slices.Clone(facts)
	bare[0] = mk("top", "TOPFACT zebracorn deploy failed, zebracorn deploy", "", "p", 10)
	if got := send(t, bare, AskOptions{}); slices.Contains(got, "NEXTFACT") {
		t.Errorf("a sessionless top fact linked %v", got)
	}
}

// promptIDs returns the facts in a prompt as their content markers, in
// the order the reader sees them.
func promptOrder(prompt string, markers ...string) []string {
	type at struct {
		m string
		i int
	}
	var found []at
	for _, m := range markers {
		if i := strings.Index(prompt, m); i >= 0 {
			found = append(found, at{m, i})
		}
	}
	slices.SortFunc(found, func(a, b at) int { return a.i - b.i })
	out := make([]string, len(found))
	for i, f := range found {
		out[i] = f.m
	}
	return out
}

// End to end through the store's identifier index: a fact that shares a
// rare identifier with the top fact is lifted into the budget; with links
// off it stays out.
func TestAsk_IdentLinksLift(t *testing.T) {
	clearRankingEnv(t)
	t.Setenv(RerankEnv, "off") // keep recall's order, so the test pins only the links
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	mk := func(id, content string, i int) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: map[string]string{}}
	}
	// Five facts match the question below the top one; the linked fact
	// matches none of its words, so recall ranks it seventh: below the
	// budget of 6, within the third more the links look at.
	facts := []types.Fact{
		mk("top", "TOPFACT zebracorn deploy failed: retry_backoff_ms too low, zebracorn deploy", 0),
		mk("x1", "X1FACT zebracorn deploy notes and zebracorn deploy plans", 1),
		mk("x2", "X2FACT zebracorn deploy rollout checklist", 2),
		mk("x3", "X3FACT zebracorn deploy dashboards", 3),
		mk("x4", "X4FACT zebracorn deploy owners list", 4),
		mk("x5", "X5FACT zebracorn deploy calendar for the quarter ahead", 5),
		// The oldest: the reader gets facts by date, so it comes first.
		mk("linked", "LINKEDFACT raised retry_backoff_ms after the incident", -1),
	}
	p, capture := newTestPipeline(t, facts, "a retry loop")
	q := "why did the zebracorn deploy fail?"
	markers := []string{"TOPFACT", "X1FACT", "X2FACT", "X3FACT", "X4FACT", "X5FACT", "LINKEDFACT"}

	t.Setenv(IdentLinksEnv, "off")
	if _, err := p.Ask(q, 6, nil, AskOptions{MaxFactsExplicit: true}); err != nil {
		t.Fatal(err)
	}
	without := promptOrder(capture.lastPrompt, markers...)
	if len(without) != 6 || slices.Contains(without, "LINKEDFACT") || without[0] != "TOPFACT" {
		t.Fatalf("links off sent %v; want the top 6 by recall, without the linked fact", without)
	}

	t.Setenv(IdentLinksEnv, "on")
	if _, err := p.Ask(q, 6, nil, AskOptions{MaxFactsExplicit: true}); err != nil {
		t.Fatal(err)
	}
	with := promptOrder(capture.lastPrompt, markers...)
	want := append(slices.Clone(without[:5]), "LINKEDFACT")
	if !slices.Equal(slices.Sorted(slices.Values(with)), slices.Sorted(slices.Values(want))) {
		t.Errorf("links on sent %v, want %v: the linked fact in place of the sixth", with, want)
	}
}

// A question about recent work lifts newer facts; with the prior off the
// tie goes back to the older one.
func TestAsk_RecencyPriorForRecentWork(t *testing.T) {
	clearRankingEnv(t) // every stage at its default
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	facts := []types.Fact{
		{ID: "a-old", Content: "OLDFACT parquet writer flush fix alpha", Source: types.SourceLLM, Timestamp: now.Add(-30 * 24 * time.Hour), Metadata: map[string]string{}},
		{ID: "b-new", Content: "NEWFACT parquet writer flush fix beta, with a longer note that dilutes its keyword score", Source: types.SourceLLM, Timestamp: now.Add(-time.Hour), Metadata: map[string]string{}},
	}
	p, capture := newTestPipeline(t, facts, "the flush fix")
	ask := func(q string) []string {
		t.Helper()
		if _, err := p.Ask(q, 1, nil, AskOptions{Now: now, MaxFactsExplicit: true}); err != nil {
			t.Fatal(err)
		}
		return promptOrder(capture.lastPrompt, "OLDFACT", "NEWFACT")
	}
	recent := "what was the last parquet writer flush fix?"
	if got := ask(recent); !slices.Equal(got, []string{"NEWFACT"}) {
		t.Errorf("recent-work question sent %v, want the newer fact", got)
	}
	t.Setenv(RecencyPriorEnv, "off")
	off := ask(recent)
	t.Setenv(RecencyPriorEnv, "")
	other := ask("which parquet writer flush fix?")
	if !slices.Equal(off, other) {
		t.Errorf("prior off sent %v, a question not about recent work %v; want the same", off, other)
	}
	if !slices.Equal(off, []string{"OLDFACT"}) {
		t.Errorf("prior off sent %v, want the older, better-matching fact", off)
	}
}

// A linked fact from outside the ranking must pass the filter and the
// window, and must not repeat a fact in the pool or one linked before it.
func TestOutsideKeep(t *testing.T) {
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	mk := func(id, content string, at time.Time) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: content, Timestamp: at}
	}
	pool := []types.Fact{mk("p", "raised retry_backoff_ms to 400", ts)}
	copyOfPool := mk("c", "Raised  retry_backoff_ms to 400", ts.Add(time.Minute))
	laterCopy := mk("c2", "raised retry_backoff_ms to 400", ts.Add(-30*time.Minute))
	fresh := mk("f", "lowered retry_backoff_ms to 100", ts)
	freshCopy := mk("g", "lowered retry_backoff_ms to 100", ts)
	late := mk("l", "set retry_backoff_ms in the config", ts.Add(48*time.Hour))
	hidden := mk("h", "hidden note on retry_backoff_ms", ts)

	keep := func(f types.Fact) bool { return f.ID != "h" }
	win := store.TimeWindow{Before: ts.Add(time.Hour)}
	k := outsideKeep(keep, win, pool, true)
	for _, c := range []struct {
		f    types.Fact
		want bool
	}{{copyOfPool, false}, {laterCopy, true}, {fresh, true}, {freshCopy, false}, {late, false}, {hidden, false}} {
		if got := k(c.f); got != c.want {
			t.Errorf("fold on: keep(%s) = %v, want %v", c.f.ID, got, c.want)
		}
	}
	k = outsideKeep(keep, store.TimeWindow{}, pool, false)
	for _, c := range []struct {
		f    types.Fact
		want bool
	}{{copyOfPool, true}, {fresh, true}, {freshCopy, true}, {late, true}, {hidden, false}} {
		if got := k(c.f); got != c.want {
			t.Errorf("fold off, no window: keep(%s) = %v, want %v", c.f.ID, got, c.want)
		}
	}
}

// A fact's length is measured over the bytes the stored average covers,
// so a fact past them is not scored as far longer than average.
func TestBM25LengthScale(t *testing.T) {
	st := store.TermStats{Docs: 1000, AvgWords: 1000, DF: map[string]int64{"zebracorn": 2}}
	mid := "zebracorn " + strings.Repeat("filler ", 1500)
	long := mid + strings.Repeat("filler ", 6000)
	q := []string{"zebracorn"}
	if a, b := bm25(st, q, mid), bm25(st, q, long); a != b {
		t.Errorf("bm25 = %v for a fact past the scanned bytes, %v for a longer one; want equal", a, b)
	}
}

// Occurrences are counted over the same bytes as the length and the
// stored frequencies: a word only past them does not score.
func TestBM25CountsOverScannedBytes(t *testing.T) {
	st := store.TermStats{Docs: 1000, AvgWords: 1000, DF: map[string]int64{"zebracorn": 2}}
	q := []string{"zebracorn"}
	past := strings.Repeat("filler ", 2*rankterms.ScanChars/7) + "zebracorn"
	if got := bm25(st, q, past); got != 0 {
		t.Errorf("bm25 = %v for a word only past the scanned bytes, want 0", got)
	}
	within := "zebracorn " + strings.Repeat("filler ", 2*rankterms.ScanChars/7)
	if got := bm25(st, q, within); got <= 0 {
		t.Errorf("bm25 = %v for a word within them, want > 0", got)
	}
}

// An ask never indexes: with the reranker and links on, a fact another
// binary wrote without indexing stays in the backlog, left to the idle
// backfill.
func TestAsk_DoesNotIndex(t *testing.T) {
	clearRankingEnv(t) // every stage at its default, so ranking reads the index
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	p, _ := newTestPipeline(t, []types.Fact{
		{ID: "a", Content: "retry_backoff_ms raised to 400", Source: types.SourceLLM, Timestamp: ts, Metadata: map[string]string{}},
	}, "raised")
	raw, err := sql.Open("sqlite", filepath.Join(p.DB.Path(), "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(`INSERT INTO facts (id, content, source, timestamp) VALUES ('b', 'retry_backoff_ms lowered to 100', 'llm', '2026-05-27T11:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	if n, err := p.DB.Store.RankBacklog(); err != nil || n != 1 {
		t.Fatalf("backlog = %d (%v), want the raw write", n, err)
	}
	if _, err := p.Ask("what is retry_backoff_ms?", 10, nil); err != nil {
		t.Fatal(err)
	}
	if n, err := p.DB.Store.RankBacklog(); err != nil || n != 1 {
		t.Errorf("backlog after an ask = %d (%v), want 1: asks do not index", n, err)
	}
}

func TestRankingIndexUsed(t *testing.T) {
	for _, c := range []struct {
		rerank, links string
		want          bool
	}{
		{"", "", true},
		{"off", "", false}, // identifier links are off by default
		{"off", "on", true},
		{"", "off", true},
		{"off", "off", false},
		{"OFF", " off ", false},
		{"off", "bogus", false}, // an invalid setting keeps its default, off
		{"bogus", "off", true},  // the reranker's default is on
	} {
		t.Setenv(RerankEnv, c.rerank)
		t.Setenv(IdentLinksEnv, c.links)
		if got := RankingIndexUsed(); got != c.want {
			t.Errorf("rerank=%q links=%q: RankingIndexUsed = %v, want %v", c.rerank, c.links, got, c.want)
		}
	}
}

// SHMEM_QA_SESSION_LINKS=off, with parent links off (their default),
// leaves the identifier-link stage alone: its settings are the stage's
// own, no session or parent lookup runs, and it ranks with the same order
// and the same entrants as with a span over a store whose facts have no
// session, which links nothing.
func TestSessionLinksOffLeavesIdentLinksUnchanged(t *testing.T) {
	clearRankingEnv(t)
	t.Setenv(IdentLinksEnv, "on")
	t.Setenv(SessionLinksEnv, "off")
	if r := rankingFromEnv(); r.IdentLinks == nil || *r.IdentLinks != defaultIdentLinks {
		t.Fatalf("session links off = %s, want the identifier-link stage alone (%s)", r, &defaultIdentLinks)
	}
	seed := fact("seed", "see internal/qa/rerank.go and #123")
	ranked := []types.Fact{seed}
	for i := range 8 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	ranked = append(ranked, fact("low", "below the cut, about internal/qa/rerank.go"))
	out := fact("out", "outside the ranking, #123 again")
	keep := func(types.Fact) bool { return true }
	s := newFakeIdents(append(slices.Clone(ranked), out)...)
	off := &IdentLinks{Seeds: 3, MaxDF: 5, Alpha: 2, Cap: 5}
	gotOff, enteredOff := off.propagate(s, ranked, nil, 6, keep, nil)
	if s.sessionCalls != 0 || s.parentCalls != 0 {
		t.Fatalf("span 0 and parent links off ran %d session and %d parent lookups", s.sessionCalls, s.parentCalls)
	}
	on := *off
	on.Span = defaultSessionSpan
	gotOn, enteredOn := on.propagate(s, ranked, nil, 6, keep, nil)
	if !slices.Equal(ids(gotOff), ids(gotOn)) || !slices.Equal(enteredOff, enteredOn) {
		t.Errorf("off = %v (entered %v); sessionless span = %v (entered %v)", ids(gotOff), enteredOff, ids(gotOn), enteredOn)
	}
	if len(enteredOff) == 0 {
		t.Errorf("no identifier links made; the comparison proves nothing: %v", ids(gotOff))
	}
}

// kinFact is a fact whose parent in the fake message tree is parent.
func kinFact(id, content, parent string) types.Fact {
	f := fact(id, content)
	if parent != "" {
		f.Metadata = map[string]string{"parent": parent}
	}
	return f
}

func TestParentLinksPropagate(t *testing.T) {
	// The seed is a reply: its parent is the prompt it answers (outside
	// the ranking), its children a tool call below the cut and a later
	// reply outside the ranking; hidden is a child the caller filters out.
	seed := kinFact("seed", "the seed fact", "prompt")
	ranked := []types.Fact{seed}
	for i := range 5 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	call := kinFact("call", "the tool call", "seed")
	ranked = append(ranked, call) // rank 6, below a budget of 6
	prompt := fact("prompt", "the prompt")
	hidden := kinFact("hidden", "a child, filtered out", "seed")
	reply := kinFact("reply", "the next reply", "seed")
	grand := kinFact("grand", "a grandchild", "reply")
	all := append(append([]types.Fact{}, ranked...), prompt, hidden, reply, grand)
	s := newFakeIdents(all...)
	keep := func(f types.Fact) bool { return f.ID != "hidden" }

	// A strong share: the parent and both kept children enter; the
	// filtered child and the grandchild do not.
	l := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5, Parents: true}
	got, entered := l.propagate(s, ranked, nil, 6, keep, nil)
	if len(got) != 6 {
		t.Fatalf("propagate kept %d facts, want the budget of 6", len(got))
	}
	if !slices.Equal(slices.Sorted(slices.Values(entered)), []types.FactID{"call", "prompt", "reply"}) {
		t.Errorf("entered = %v, want call, prompt and reply", entered)
	}
	for _, id := range []string{"hidden", "grand"} {
		if slices.Contains(ids(got), id) {
			t.Errorf("%s entered: %v", id, ids(got))
		}
	}
	if s.parentCalls != 1 {
		t.Errorf("ran %d parent lookups, want one batched lookup", s.parentCalls)
	}
	// Cap bounds parent entrants as it does identifier ones.
	lc := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 1, Parents: true}
	if _, entered = lc.propagate(s, ranked, nil, 6, keep, nil); len(entered) != 1 {
		t.Errorf("Cap 1 let %d facts in", len(entered))
	}
	// Off by default: the lookup is not run and nothing is linked.
	l0 := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 5}
	s.parentCalls = 0
	if _, entered = l0.propagate(s, ranked, nil, 6, keep, nil); len(entered) != 0 {
		t.Errorf("parent links off linked %v", entered)
	}
	if s.parentCalls != 0 {
		t.Errorf("parent links off ran %d lookups, want none", s.parentCalls)
	}
	// A padded seed passes nothing to its relatives.
	if _, entered = l.propagate(s, ranked, map[types.FactID]bool{"seed": true}, 6, keep, nil); len(entered) != 0 {
		t.Errorf("a padded seed linked %v", entered)
	}
	// A seed with no message-tree node (no fact_message row) has no
	// parent links.
	bare := fact("bare", "a seed with no node")
	noNode := append([]types.Fact{bare}, ranked[1:]...)
	s.facts["bare"] = bare
	s.order = append(s.order, "bare")
	if _, entered = l.propagate(s, noNode, nil, 6, keep, nil); len(entered) != 0 {
		t.Errorf("a seed without a node linked %v", entered)
	}

	// A fact linked by identifier, session and parent from one seed gets
	// the seed's share once: call (rank 6) needs a share of more than
	// 60*(1/65-1/66) ~ 0.014 to pass r4, so 0.012 counted once falls
	// short and counted three times would pass.
	idSeed := types.Fact{ID: "seed", Content: "see internal/qa/rerank.go",
		Metadata: map[string]string{"parent": "prompt", "session_id": "S"}}
	idCall := types.Fact{ID: "call", Content: "ran internal/qa/rerank.go",
		Metadata: map[string]string{"parent": "seed", "session_id": "S"}}
	s.facts["seed"], s.facts["call"] = idSeed, idCall
	three := slices.Clone(ranked)
	three[0], three[6] = idSeed, idCall
	lb := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 0.012, Cap: 5, Span: 5, Parents: true}
	if got, _ = lb.propagate(s, three, nil, 6, keep, nil); slices.Contains(ids(got), "call") {
		t.Errorf("a fact linked three ways was credited more than once: %v", ids(got))
	}
	lb.Alpha = 0.025
	if got, _ = lb.propagate(s, three, nil, 6, keep, nil); !slices.Contains(ids(got), "call") {
		t.Errorf("a share of 0.025 should lift call: %v", ids(got))
	}
}

// Parent links on over facts with no message-tree node give exactly what
// identifier links alone give, and off runs no lookup.
func TestParentLinksOffLeavesIdentLinksUnchanged(t *testing.T) {
	seed := fact("seed", "see internal/qa/rerank.go and #123")
	ranked := []types.Fact{seed}
	for i := range 8 {
		ranked = append(ranked, fact(fmt.Sprintf("r%d", i), fmt.Sprintf("ranked filler %c", 'a'+i)))
	}
	ranked = append(ranked, fact("low", "below the cut, about internal/qa/rerank.go"))
	out := fact("out", "outside the ranking, #123 again")
	keep := func(types.Fact) bool { return true }
	s := newFakeIdents(append(slices.Clone(ranked), out)...)
	off := &IdentLinks{Seeds: 3, MaxDF: 5, Alpha: 2, Cap: 5}
	gotOff, enteredOff := off.propagate(s, ranked, nil, 6, keep, nil)
	if s.parentCalls != 0 {
		t.Fatalf("parent links off ran %d lookups", s.parentCalls)
	}
	on := *off
	on.Parents = true
	gotOn, enteredOn := on.propagate(s, ranked, nil, 6, keep, nil)
	if !slices.Equal(ids(gotOff), ids(gotOn)) || !slices.Equal(enteredOff, enteredOn) {
		t.Errorf("off = %v (entered %v); nodeless on = %v (entered %v)", ids(gotOff), enteredOff, ids(gotOn), enteredOn)
	}
	if len(enteredOff) == 0 {
		t.Errorf("no identifier links made; the comparison proves nothing: %v", ids(gotOff))
	}
}

// End to end over a real store: the prompt the top fact answers, matching
// none of the question's words, enters the budget with parent links on,
// and stays out with them off, with identifier links off, when the
// caller's filter excludes it, or when the top fact has no message ids.
func TestAsk_ParentLinksLift(t *testing.T) {
	clearRankingEnv(t)
	t.Setenv(RerankEnv, "off")
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	mk := func(id, content, project string, i int, kv ...string) types.Fact {
		meta := map[string]string{"project": project}
		for j := 0; j+1 < len(kv); j += 2 {
			meta[kv[j]] = kv[j+1]
		}
		return types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: meta}
	}
	// Session links are on by default and would reach the prompt, the
	// reply's neighbour in the session; turn them off so the test pins
	// only the parent links.
	t.Setenv(SessionLinksEnv, "off")
	msg := func(m, parent string) []string {
		return []string{"session_id", "s1", types.MetaMessageID, m, types.MetaParentMessageID, parent}
	}
	facts := []types.Fact{
		mk("ask", "ASKFACT please look into the retry loop", "p", 0, msg("u1", "")...),
		mk("top", "TOPFACT zebracorn deploy failed, zebracorn deploy", "p", 40, msg("a1", "u1")...),
		mk("x1", "X1FACT zebracorn deploy notes and zebracorn deploy plans", "p", 1),
		mk("x2", "X2FACT zebracorn deploy rollout checklist", "p", 2),
		mk("x3", "X3FACT zebracorn deploy dashboards", "p", 3),
		mk("x4", "X4FACT zebracorn deploy owners list", "p", 4),
		mk("x5", "X5FACT zebracorn deploy calendar for the quarter ahead", "p", 5),
	}
	q := "why did the zebracorn deploy fail?"
	markers := []string{"ASKFACT", "TOPFACT", "X1FACT", "X2FACT", "X3FACT", "X4FACT", "X5FACT"}
	send := func(t *testing.T, facts []types.Fact, opts AskOptions) []string {
		t.Helper()
		p, capture := newTestPipeline(t, facts, "a retry loop")
		opts.MaxFactsExplicit = true
		if _, err := p.Ask(q, 6, nil, opts); err != nil {
			t.Fatal(err)
		}
		return promptOrder(capture.lastPrompt, markers...)
	}

	if got := send(t, facts, AskOptions{}); slices.Contains(got, "ASKFACT") {
		t.Fatalf("parent links unset sent %v, want no ASKFACT", got)
	}
	t.Setenv(ParentLinksEnv, "on")
	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "ASKFACT") || len(got) != 6 {
		t.Errorf("parent links on sent %v, want ASKFACT within the budget of 6", got)
	}
	t.Setenv(ParentLinksEnv, "off")
	if got := send(t, facts, AskOptions{}); slices.Contains(got, "ASKFACT") {
		t.Errorf("parent links off sent %v, want no ASKFACT", got)
	}
	t.Setenv(ParentLinksEnv, "on")
	// Still on with identifier links off.
	t.Setenv(IdentLinksEnv, "off")
	if got := send(t, facts, AskOptions{}); !slices.Contains(got, "ASKFACT") {
		t.Errorf("identifier links off, parent links on sent %v, want ASKFACT", got)
	}
	t.Setenv(IdentLinksEnv, "")
	// The parent in another project is not linked into a project-scoped
	// answer.
	moved := slices.Clone(facts)
	moved[0] = mk("ask", "ASKFACT please look into the retry loop", "q", 0, msg("u1", "")...)
	if got := send(t, moved, AskOptions{Meta: types.MetaFilter{"project": {"p"}}}); slices.Contains(got, "ASKFACT") {
		t.Errorf("a fact outside the project was linked in: %v", got)
	}
	// Without message ids the top fact has no node and links nothing.
	bare := slices.Clone(facts)
	bare[1] = mk("top", "TOPFACT zebracorn deploy failed, zebracorn deploy", "p", 40, "session_id", "s1")
	if got := send(t, bare, AskOptions{}); slices.Contains(got, "ASKFACT") {
		t.Errorf("a top fact with no node linked %v", got)
	}
}
