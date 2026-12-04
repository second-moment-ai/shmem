package qa

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseRerank(t *testing.T) {
	r, err := ParseRerank("")
	if err != nil || r != nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	r, err = ParseRerank("400:1:0.5:0.25:0")
	if err != nil {
		t.Fatal(err)
	}
	if r.N != 400 || r.Prior != 1 || r.Tri != 0.5 || r.BM25 != 0.25 || r.Emb != 0 || r.PriorScale != defaultRerankPriorScale {
		t.Fatalf("parsed %+v", r)
	}
	r, err = ParseRerank("300:1:1:0:0:150")
	if err != nil || r.PriorScale != 150 {
		t.Fatalf("scale: %+v %v", r, err)
	}
	for _, bad := range []string{"400", "1:1:1:1:1", "400:0:0:0:0", "400:-1:1:0:0", "400:1:1:0:0:0", "400:101:0:0:0", "x:1:1:1:1"} {
		if _, err := ParseRerank(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestRerankDepth(t *testing.T) {
	var off *Rerank
	if off.recallDepth(100) != 100 {
		t.Fatal("off changes depth")
	}
	if (&Rerank{N: 400}).recallDepth(319) != 400 || (&Rerank{N: 200}).recallDepth(319) != 319 {
		t.Fatal("depth")
	}
}

func facts(contents ...string) []types.Fact {
	out := make([]types.Fact, len(contents))
	for i, c := range contents {
		out[i] = types.Fact{ID: types.FactID(string(rune('a' + i))), Content: c}
	}
	return out
}

func idString(fs []types.Fact) string {
	s := ""
	for _, f := range fs {
		s += string(f.ID)
	}
	return s
}

func TestRerankPriorOnlyKeepsOrder(t *testing.T) {
	fs := facts("one thing", "another thing", "rare zq7x token", "last")
	r := &Rerank{N: 10, Prior: 1, PriorScale: 50}
	if got := idString(r.apply(nil, nil, "zq7x", nil, fs)); got != "abcd" {
		t.Fatalf("order %s", got)
	}
}

func TestRerankTrigramPromotesRareMatch(t *testing.T) {
	fs := facts("the build and the tests", "the the the the", "deploy log for zq7x-build", "nothing here")
	r := &Rerank{N: 10, Tri: 1, PriorScale: 50}
	got := r.apply(nil, nil, "where is zq7x", nil, fs)
	if got[0].ID != "c" {
		t.Fatalf("order %s", idString(got))
	}
}

func TestRerankOnlyTopN(t *testing.T) {
	fs := facts("x", "y", "z", "zq7x match")
	r := &Rerank{N: 2, Tri: 1, PriorScale: 50}
	got := r.apply(nil, nil, "zq7x", nil, fs)
	if idString(got) != "abcd" && idString(got) != "bacd" {
		t.Fatalf("below N moved: %s", idString(got))
	}
	if idString(got)[2:] != "cd" {
		t.Fatalf("tail %s", idString(got))
	}
}

func TestRerankStatsIDF(t *testing.T) {
	st := buildRerankStats(facts("common word here", "common word there", "common rare"))
	if st.docs != 3 || st.avgLen <= 0 {
		t.Fatalf("stats %+v", st)
	}
	if st.idf(st.wordDF[wordHash("common")]) >= st.idf(st.wordDF[wordHash("rare")]) {
		t.Fatal("rare word should weigh more")
	}
	if st.bm25([]string{"rare"}, "common rare") <= st.bm25([]string{"rare"}, "common word") {
		t.Fatal("bm25 should reward the match")
	}
	g := distinctTrigrams("rar", 10)
	if len(g) != 1 || st.triIDF(g[0]) <= st.triIDF(distinctTrigrams("com", 10)[0]) {
		t.Fatal("rare trigram should weigh more")
	}
}

func TestRerankDumpAndEmb(t *testing.T) {
	var rows []RerankRow
	r := &Rerank{N: 3, Prior: 1, Emb: 1, PriorScale: 50, Dump: func(x []RerankRow) { rows = x }}
	r.apply(nil, fakeEmbedder{}, "q", nil, facts("aaa", "bbbb", "c"))
	if len(rows) != 3 || rows[0].Rank != 1 || rows[2].Rank != 3 {
		t.Fatalf("rows %+v", rows)
	}
}

type fakeEmbedder struct{}

func (fakeEmbedder) Embed(texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, s := range texts {
		out[i] = []float32{float32(len(s)), 1}
	}
	return out, nil
}
func (fakeEmbedder) ModelID() string { return "fake" }

func TestDistinctTrigramsFoldsSpace(t *testing.T) {
	a := distinctTrigrams("Ab  c", 100)
	b := distinctTrigrams("ab c", 100)
	if len(a) != len(b) {
		t.Fatalf("%v vs %v", a, b)
	}
	for i := range a {
		if a[i] != b[i] {
			t.Fatalf("%v vs %v", a, b)
		}
	}
}

func TestRerankExternal(t *testing.T) {
	r := &Rerank{N: 10, Prior: 1, PriorScale: 50, External: map[types.FactID]float64{"c": 2, "b": 2, "d": 1}}
	if got := idString(r.apply(nil, nil, "q", nil, facts("w", "x", "y", "z"))); got != "bcda" {
		t.Fatalf("order %s", got)
	}
}

func TestRerankLenPenalty(t *testing.T) {
	long := ""
	for range 400 {
		long += "padding text "
	}
	fs := facts(long+" zq7x", "short zq7x", "nothing")
	r, err := ParseRerank("10:0:0:1:0:50:1")
	if err != nil || r.Len != 1 {
		t.Fatalf("%+v %v", r, err)
	}
	if got := r.apply(nil, nil, "zq7x", nil, fs); got[0].ID != "b" {
		t.Fatalf("order %s", idString(got))
	}
}
