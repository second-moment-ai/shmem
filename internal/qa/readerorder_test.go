package qa

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

func TestReaderOrderFromEnv(t *testing.T) {
	var stderr bytes.Buffer
	warn.SetOutput(&stderr)
	warn.Reset()
	t.Cleanup(func() { warn.SetOutput(os.Stderr); warn.Reset() })
	for _, c := range []struct {
		val  string
		want ReaderOrder
		warn bool
	}{
		{"", ReaderOrderDate, false},
		{"date", ReaderOrderDate, false},
		{"rank", ReaderOrderRank, false},
		{" Rank-Linked-Last ", ReaderOrderRankLinkedLast, false},
		{"relevance", ReaderOrderDate, true},
	} {
		stderr.Reset()
		warn.Reset()
		t.Setenv(ReaderOrderEnv, c.val)
		if got := readerOrderFromEnv(); got != c.want {
			t.Errorf("%q: got %s, want %s", c.val, got, c.want)
		}
		if warned := strings.Contains(stderr.String(), ReaderOrderEnv); warned != c.warn {
			t.Errorf("%q: warned=%v, want %v (%q)", c.val, warned, c.warn, stderr.String())
		}
	}
}

// readerFacts: two conversations a day apart, passed in ranking order
// (the later conversation's reply ranks first), plus one more turn of the
// earlier one ranked last.
func readerFacts() []types.Fact {
	day1 := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	day2 := day1.Add(24*time.Hour + 5*time.Hour)
	mk := func(id, sid string, turn string, ts time.Time, src types.Source, content string) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: content, Source: src, Timestamp: ts,
			Metadata: map[string]string{"session_id": sid, "turn_idx": turn}}
	}
	return []types.Fact{
		mk("b2", "s-b", "1", day2.Add(time.Minute), types.SourceLLM, "BREPLY the plumber comes Tuesday"),
		mk("a1", "s-a", "0", day1, types.SourceUser, "AASK I booked a plumber"),
		mk("b1", "s-b", "0", day2, types.SourceUser, "BASK when does the plumber come?"),
		mk("a2", "s-a", "1", day1.Add(time.Minute), types.SourceLLM, "AREPLY noted, a plumber"),
	}
}

// The date layout is today's format, byte for byte: Ask's default and
// an explicit "date" render what FormatContextNumbered renders.
func TestReaderOrderDateUnchanged(t *testing.T) {
	facts := readerFacts()
	want, wantRecs := FormatContextNumbered(facts, 0, nil, nil)
	ordered, lay := layoutFor(ReaderOrderDate, facts, map[types.FactID]int{"a1": 0}, []types.FactID{"b2"})
	if !slices.EqualFunc(ordered, facts, func(a, b types.Fact) bool { return a.ID == b.ID }) || lay.rank || lay.tail != nil {
		t.Fatalf("date layout reordered the facts or set a layout: %v", lay)
	}
	got, recs := formatContext(ordered, 0, nil, nil, newOwnership(nil, false), true, lay)
	if got != want || len(recs) != len(wantRecs) {
		t.Errorf("date layout changed the context:\n%s\nwant:\n%s", got, want)
	}
	if strings.Contains(got, rankOrderNote) || !strings.Contains(got, "=== 2026/03/01 ===") {
		t.Errorf("date layout lost its date lines or gained the rank note:\n%s", got)
	}
}

// Rank keeps each conversation together, in turn order, puts the
// conversations in the order their best fact ranks, and dates each one in
// its header.
func TestReaderOrderRankLayout(t *testing.T) {
	facts := readerFacts()
	ordered, lay := layoutFor(ReaderOrderRank, facts, nil, nil)
	got, recs := formatContext(ordered, 0, nil, nil, newOwnership(nil, false), true, lay)
	if order := promptOrder(got, "BASK", "BREPLY", "AASK", "AREPLY"); !slices.Equal(order, []string{"BASK", "BREPLY", "AASK", "AREPLY"}) {
		t.Errorf("rank order = %v, want the later conversation first, each in turn order\n%s", order, got)
	}
	for _, want := range []string{rankOrderNote, "--- Conversation on 2026/03/02 at 14:00 ---", "--- Conversation on 2026/03/01 at 09:00 ---"} {
		if !strings.Contains(got, want) {
			t.Errorf("rank context lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "===") {
		t.Errorf("rank context kept date lines:\n%s", got)
	}
	// Record labels follow the rendered order.
	if len(recs) != 4 || recs[0].ID != "b1" || recs[2].ID != "a1" {
		t.Errorf("records = %v, want the rendered order", recs)
	}
}

// Rank-linked-last puts the rest back in their order before the links
// and the linked facts at the end, in a group of their own even when they
// share a conversation with a fact above.
func TestReaderOrderRankLinkedLast(t *testing.T) {
	facts := readerFacts()
	// Before the links, the earlier conversation ranked first; b2 came
	// in through a link.
	preRank := map[types.FactID]int{"a1": 0, "a2": 1, "b1": 2}
	ordered, lay := layoutFor(ReaderOrderRankLinkedLast, facts, preRank, []types.FactID{"b2"})
	ids := make([]types.FactID, len(ordered))
	for i, f := range ordered {
		ids[i] = f.ID
	}
	if !slices.Equal(ids, []types.FactID{"a1", "a2", "b1", "b2"}) || !lay.rank || !lay.tail["b2"] {
		t.Fatalf("ordered %v layout %+v, want a1 a2 b1 then the linked b2", ids, lay)
	}
	got, _ := formatContext(ordered, 0, nil, nil, newOwnership(nil, false), true, lay)
	if order := promptOrder(got, "AASK", "AREPLY", "BASK", "BREPLY"); !slices.Equal(order, []string{"AASK", "AREPLY", "BASK", "BREPLY"}) {
		t.Errorf("order = %v\n%s", order, got)
	}
	if n := strings.Count(got, "--- Conversation on 2026/03/02"); n != 2 {
		t.Errorf("want the linked fact in its own group (2 headers for s-b), got %d:\n%s", n, got)
	}

	// No linked facts: the same as rank.
	ordered, lay = layoutFor(ReaderOrderRankLinkedLast, facts, preRank, nil)
	if ordered[0].ID != "b2" || !lay.rank || lay.tail != nil {
		t.Errorf("without links: %v %+v, want rank's layout", ordered[0].ID, lay)
	}
	// A fact without a place before the links (the asker sample) keeps
	// the arrival order for the rest.
	ordered, _ = layoutFor(ReaderOrderRankLinkedLast, facts, map[types.FactID]int{"a1": 0}, []types.FactID{"b2"})
	if ordered[0].ID != "a1" || ordered[1].ID != "b1" || ordered[3].ID != "b2" {
		t.Errorf("partial preRank: got %v %v %v %v", ordered[0].ID, ordered[1].ID, ordered[2].ID, ordered[3].ID)
	}
}

// End to end: unset and "date" send the same prompt; rank-linked-last
// sends the same facts with the linked one last.
func TestAsk_ReaderOrder(t *testing.T) {
	clearRankingEnv(t)
	t.Setenv(RerankEnv, "off")
	ts := time.Date(2026, 5, 27, 10, 0, 0, 0, time.UTC)
	mk := func(id, content string, i int) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: content, Source: types.SourceLLM, Timestamp: ts.Add(time.Duration(i) * time.Minute), Metadata: map[string]string{}}
	}
	facts := []types.Fact{
		mk("top", "TOPFACT zebracorn deploy failed: retry_backoff_ms too low, zebracorn deploy", 0),
		mk("x1", "X1FACT zebracorn deploy notes and zebracorn deploy plans", 1),
		mk("x2", "X2FACT zebracorn deploy rollout checklist", 2),
		mk("x3", "X3FACT zebracorn deploy dashboards", 3),
		mk("x4", "X4FACT zebracorn deploy owners list", 4),
		mk("x5", "X5FACT zebracorn deploy calendar for the quarter ahead", 5),
		// The oldest, so the date order reads it first.
		mk("linked", "LINKEDFACT raised retry_backoff_ms after the incident", -1),
	}
	p, capture := newTestPipeline(t, facts, "a retry loop")
	q := "why did the zebracorn deploy fail?"
	markers := []string{"TOPFACT", "X1FACT", "X2FACT", "X3FACT", "X4FACT", "X5FACT", "LINKEDFACT"}
	ask := func(order string) string {
		t.Helper()
		t.Setenv(ReaderOrderEnv, order)
		if _, err := p.Ask(q, 6, nil, AskOptions{MaxFactsExplicit: true, Now: ts.Add(time.Hour)}); err != nil {
			t.Fatal(err)
		}
		return capture.lastPrompt
	}

	unset := ask("")
	if date := ask("date"); date != unset {
		t.Errorf("date changed the prompt:\n%s\nwant:\n%s", date, unset)
	}
	dateOrder := promptOrder(unset, markers...)
	if len(dateOrder) != 6 || dateOrder[0] != "LINKEDFACT" {
		t.Fatalf("date order %v, want the linked fact in and first (oldest)", dateOrder)
	}

	last := promptOrder(ask("rank-linked-last"), markers...)
	if want := append(slices.Clone(dateOrder[1:]), "LINKEDFACT"); !slices.Equal(last, want) {
		t.Errorf("rank-linked-last order %v, want %v", last, want)
	}
	rank := ask("rank")
	if !strings.Contains(rank, rankOrderNote) || !slices.Equal(slices.Sorted(slices.Values(promptOrder(rank, markers...))), slices.Sorted(slices.Values(dateOrder))) {
		t.Errorf("rank sent other facts or no note:\n%s", rank)
	}
}
