package qa

import (
	"reflect"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseLocality(t *testing.T) {
	l, err := ParseLocality("20:10:20:0.25:20")
	if err != nil || l == nil || *l != (Locality{Seeds: 20, Span: 10, MaxDF: 20, Alpha: 0.25, Cap: 20}) {
		t.Fatalf("got %+v, %v", l, err)
	}
	l, err = ParseLocality("5:0:10:1:3:inlist")
	if err != nil || !l.InListOnly || l.Span != 0 {
		t.Fatalf("got %+v, %v", l, err)
	}
	if l, err := ParseLocality(""); l != nil || err != nil {
		t.Fatalf("empty: %+v, %v", l, err)
	}
	for _, bad := range []string{"1:2:3", "0:1:1:1:1", "1:0:0:1:1", "1:1:1:0:1", "1:1:1:x:1", "1:1:1:1:0", "1:1:1:1:1:other", "-1:1:1:1:1"} {
		if _, err := ParseLocality(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	var off *Experiment
	if off.locality() != nil {
		t.Fatal("nil experiment must be off")
	}
}

func TestIdentifiers(t *testing.T) {
	got := identifiers("see internal/qa/x.go and abc1234 in #512, call fooBar or snake_case_name; the word decade stays out")
	var keys []string
	for _, w := range got {
		keys = append(keys, strings.Join(w, " "))
	}
	want := map[string]bool{"internal qa x go": true, "abc1234": true, "512": false, "snake case name": true, "foobar": true}
	have := map[string]bool{}
	for _, k := range keys {
		have[k] = true
	}
	for k, w := range want {
		if have[k] != w {
			t.Errorf("%q: have %v want %v (all %v)", k, have[k], w, keys)
		}
	}
	if have["decade"] {
		t.Errorf("a plain hex-letter word must not count: %v", keys)
	}
}

// fakeLocStore is a store of facts in time order with a phrase index.
type fakeLocStore struct {
	facts []types.Fact
}

func (s *fakeLocStore) Neighbors(id types.FactID, w int) ([]types.FactID, error) {
	for i, f := range s.facts {
		if f.ID == id {
			var out []types.FactID
			for _, n := range s.facts[max(0, i-w):min(len(s.facts), i+w+1)] {
				out = append(out, n.ID)
			}
			return out, nil
		}
	}
	return nil, nil
}

func (s *fakeLocStore) GetMany(ids []types.FactID) ([]types.Fact, error) {
	var out []types.Fact
	for _, id := range ids {
		for _, f := range s.facts {
			if f.ID == id {
				out = append(out, f)
			}
		}
	}
	return out, nil
}

func (s *fakeLocStore) match(m string) []types.Fact {
	p := strings.Trim(m, `"`)
	var out []types.Fact
	for _, f := range s.facts {
		for _, w := range identifiers(f.Content) {
			if strings.Join(w, " ") == p {
				out = append(out, f)
				break
			}
		}
	}
	return out
}

func (s *fakeLocStore) KeywordMatchIDs(m string, limit int) ([]types.FactID, error) {
	var out []types.FactID
	for _, f := range s.match(m) {
		if len(out) == limit {
			break
		}
		out = append(out, f.ID)
	}
	return out, nil
}

func locFact(id, sess, content string) types.Fact {
	return types.Fact{ID: types.FactID(id), Content: content, Metadata: map[string]string{"session_id": sess}}
}

func ids(fs []types.Fact) []string {
	var out []string
	for _, f := range fs {
		out = append(out, string(f.ID))
	}
	return out
}

func TestLocalityPropagate(t *testing.T) {
	// Store time order: a, n1 (same session as a), x (other session), b, c, d, e, r (shares a rare path with b).
	st := &fakeLocStore{facts: []types.Fact{
		locFact("a", "s1", "seed one"),
		locFact("n1", "s1", "a later step"),
		locFact("x", "s2", "unrelated"),
		locFact("b", "s3", "touches pkg/mod/file.go"),
		locFact("c", "s4", "filler"),
		locFact("d", "s4", "filler"),
		locFact("e", "s4", "filler"),
		locFact("r", "s5", "also pkg/mod/file.go here"),
	}}
	get := func(id string) types.Fact {
		f, _ := st.GetMany([]types.FactID{types.FactID(id)})
		return f[0]
	}
	ranked := []types.Fact{get("a"), get("b"), get("c"), get("d"), get("e")}

	// Session link only, in-list only: n1 is outside, nothing changes.
	l := &Locality{Seeds: 2, Span: 1, Alpha: 1, Cap: 5, InListOnly: true}
	got, tr := l.propagate(st, ranked, 4, nil)
	if !reflect.DeepEqual(ids(got), []string{"a", "b", "c", "d", "e"}) || len(tr.Entered) != 0 {
		t.Fatalf("inlist: %v %+v", ids(got), tr)
	}

	// Session and identifier links from outside: n1 (same session as a)
	// and r (shares the path with b) enter; x (other session) does not.
	l = &Locality{Seeds: 2, Span: 1, MaxDF: 5, Alpha: 1, Cap: 5}
	got, tr = l.propagate(st, ranked, 4, nil)
	head := ids(got[:4])
	if !contains(head, "n1") || !contains(head, "r") || contains(ids(got), "x") {
		t.Fatalf("outside: %v %+v", ids(got), tr)
	}
	if tr.Outside != 2 || tr.BySession != 1 || tr.ByIdentifier != 1 || tr.Identifiers != 1 {
		t.Fatalf("trace: %+v", tr)
	}
	// The displaced ranked facts stay behind the cut, in ranking order.
	if !reflect.DeepEqual(ids(got[4:]), []string{"c", "d", "e"}) {
		t.Fatalf("tail: %v", ids(got))
	}

	// Cap 1 admits only the strongest entrant.
	l.Cap = 1
	got, tr = l.propagate(st, ranked, 4, nil)
	if len(tr.Entered) != 1 || len(got) != 6 {
		t.Fatalf("cap: %v %+v", ids(got), tr)
	}

	// The caller's filter applies to outside facts.
	l.Cap = 5
	got, _ = l.propagate(st, ranked, 4, func(f types.Fact) bool { return f.ID != "r" })
	if contains(ids(got), "r") {
		t.Fatalf("filter: %v", ids(got))
	}

	// Off or empty input returns the ranking unchanged.
	var off *Locality
	if got, _ := off.propagate(st, ranked, 4, nil); !reflect.DeepEqual(ids(got), ids(ranked)) {
		t.Fatalf("off: %v", ids(got))
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestLocalityTail(t *testing.T) {
	for _, v := range []string{"", "pre", "post", "post-own"} {
		if got, err := ParseLocTail(v); err != nil || got != v {
			t.Errorf("%q: %q %v", v, got, err)
		}
	}
	if _, err := ParseLocTail("other"); err == nil {
		t.Error("want an error")
	}

	st := &fakeLocStore{facts: []types.Fact{
		locFact("a", "s1", "seed one"),
		locFact("n1", "s1", "a later step"),
		locFact("b", "s3", "touches pkg/mod/file.go"),
		locFact("c", "s4", "filler"),
		locFact("d", "s4", "filler"),
		locFact("r", "s5", "also pkg/mod/file.go here"),
	}}
	fs, _ := st.GetMany([]types.FactID{"a", "b", "c", "d"})
	ranked := fs
	// Pre: the facts that kept their place in rank order, then the lifted.
	l := &Locality{Seeds: 2, Span: 1, MaxDF: 5, Alpha: 1, Cap: 5, Tail: LocTailPre}
	got, tr := l.propagate(st, ranked, 4, nil)
	if len(tr.Entered) != 2 || !reflect.DeepEqual(ids(got[:2]), []string{"a", "b"}) || !contains(ids(got[2:4]), "n1") || !contains(ids(got[2:4]), "r") {
		t.Fatalf("pre: %v %+v", ids(got), tr)
	}
	// Post: the same facts, lifted ones last.
	sent := []types.Fact{ranked[1], locFact("n1", "s1", ""), ranked[0], locFact("p", "s1", ""), ranked[2]}
	l.Tail = LocTailPost
	out := l.tailOrder(sent, []types.FactID{"n1"}, nil, map[types.FactID]bool{"p": true})
	if !reflect.DeepEqual(ids(out), []string{"b", "a", "p", "c", "n1"}) {
		t.Fatalf("post: %v", ids(out))
	}
	// Post-own: the rest back in their earlier order, p behind a.
	l.Tail = LocTailPostOwn
	pre := map[types.FactID]int{"a": 0, "b": 1, "c": 2}
	out = l.tailOrder(sent, []types.FactID{"n1"}, pre, map[types.FactID]bool{"p": true})
	if !reflect.DeepEqual(ids(out), []string{"a", "p", "b", "c", "n1"}) {
		t.Fatalf("post-own: %v", ids(out))
	}
	// Without an earlier place for every fact, post-own falls back to post.
	delete(pre, "c")
	out = l.tailOrder(sent, []types.FactID{"n1"}, pre, map[types.FactID]bool{"p": true})
	if !reflect.DeepEqual(ids(out), []string{"b", "a", "p", "c", "n1"}) {
		t.Fatalf("fallback: %v", ids(out))
	}
	// Off: unchanged.
	l.Tail = ""
	if out := l.tailOrder(sent, []types.FactID{"n1"}, nil, nil); !reflect.DeepEqual(ids(out), ids(sent)) {
		t.Fatalf("off: %v", ids(out))
	}
}
