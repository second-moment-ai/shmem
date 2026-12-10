package qa

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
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
	for _, e := range []string{RecencyPriorEnv, RerankEnv, IdentLinksEnv, FoldRepeatsEnv} {
		t.Setenv(e, "")
	}
}

func TestRankingDefaultsOnAndOff(t *testing.T) {
	clearRankingEnv(t)
	r := rankingFromEnv()
	want := "recency_prior=6h0m0s rerank=300:0.5:150:0.25 ident_links=20:20:0.25:20 fold_repeats=on"
	if got := r.String(); got != want {
		t.Errorf("defaults = %q, want %q", got, want)
	}
	for _, e := range []string{RecencyPriorEnv, RerankEnv, IdentLinksEnv, FoldRepeatsEnv} {
		t.Setenv(e, "off")
	}
	r = rankingFromEnv()
	want = "recency_prior=off rerank=off ident_links=off fold_repeats=off"
	if got := r.String(); got != want {
		t.Errorf("all off = %q, want %q", got, want)
	}
	t.Setenv(RecencyPriorEnv, "24h")
	t.Setenv(RerankEnv, "100:1:50:0")
	t.Setenv(IdentLinksEnv, "10:5:0.5:3")
	r = rankingFromEnv()
	if r.RecencyHalfLife != 24*time.Hour || *r.Rerank != (Rerank{N: 100, BM25: 1, PriorScale: 50}) ||
		*r.IdentLinks != (IdentLinks{Seeds: 10, MaxDF: 5, Alpha: 0.5, Cap: 3}) {
		t.Errorf("overrides = %s", r)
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
		{FoldRepeatsEnv, "maybe"},
	} {
		stderr.Reset()
		warn.Reset()
		clearRankingEnv(t)
		t.Setenv(c.env, c.val)
		if got := rankingFromEnv(); got.String() != (Ranking{
			RecencyHalfLife: defaultRecencyHalfLife, Rerank: &defaultRerank, IdentLinks: &defaultIdentLinks,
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
// the store indexes them.
type fakeIdents struct {
	facts map[types.FactID]types.Fact
	order []types.FactID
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
	got, entered := l.propagate(s, ranked, nil, 6, keep)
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
	got, entered = strong.propagate(s, ranked, nil, 6, keep)
	if !slices.Contains(ids(got), "outside") || slices.Contains(ids(got), "hidden") || slices.Contains(ids(got), "event") {
		t.Errorf("strong links = %v, want outside in, hidden and event out", ids(got))
	}
	capped := &IdentLinks{Seeds: 1, MaxDF: 5, Alpha: 2, Cap: 1}
	if _, entered = capped.propagate(s, ranked, nil, 6, keep); len(entered) != 1 {
		t.Errorf("Cap 1 let %d facts in", len(entered))
	}

	// A seed that full-scan recall padded in matched nothing in the
	// question, so it passes no score along its identifiers.
	if got, entered = l.propagate(s, ranked, map[types.FactID]bool{"seed": true}, 6, keep); len(entered) != 0 {
		t.Errorf("a padded seed linked %v in: %v", entered, ids(got))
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

	t.Setenv(IdentLinksEnv, "")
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
		{"off", "", true},
		{"", "off", true},
		{"off", "off", false},
		{"OFF", " off ", false},
		{"off", "bogus", true}, // an invalid setting keeps its default, on
	} {
		t.Setenv(RerankEnv, c.rerank)
		t.Setenv(IdentLinksEnv, c.links)
		if got := RankingIndexUsed(); got != c.want {
			t.Errorf("rerank=%q links=%q: RankingIndexUsed = %v, want %v", c.rerank, c.links, got, c.want)
		}
	}
}
