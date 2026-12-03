package qa

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func plFact(id, turn, parent, tool string) types.Fact {
	m := map[string]string{}
	if turn != "" {
		m["turn_id"] = turn
	}
	if parent != "" {
		m["parent_turn_id"] = parent
	}
	if tool != "" {
		m["tool_use_id"] = tool
	}
	return types.Fact{ID: types.FactID(id), Metadata: m}
}

func plIDs(fs []types.Fact) []string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = string(f.ID)
	}
	return out
}

func TestParseParentLink(t *testing.T) {
	pl, err := ParseParentLink("10:3:33")
	if err != nil || pl == nil || pl.Anchors != 10 || pl.Span != 3 || pl.ExtraPct != 33 {
		t.Fatalf("got %+v, %v", pl, err)
	}
	if pl, err := ParseParentLink(""); pl != nil || err != nil {
		t.Fatalf("empty: got %+v, %v", pl, err)
	}
	for _, bad := range []string{"10", "10:3", "a:3:33", "10:0:33", "10:3:-1"} {
		if _, err := ParseParentLink(bad); err == nil {
			t.Errorf("%q: want an error", bad)
		}
	}
	if got := pl.recallDepth(120); got != 159 {
		t.Errorf("recallDepth(120) = %d, want 159", got)
	}
	var off *ParentLink
	if got := off.recallDepth(120); got != 120 {
		t.Errorf("off recallDepth = %d", got)
	}
}

func TestAdmitParentLinked(t *testing.T) {
	ranked := []types.Fact{
		plFact("a", "t1", "t0", ""), // anchor
		plFact("b", "", "", ""),     // no metadata: never an anchor
		plFact("c", "t3", "", "u1"), // anchor
		plFact("d", "t4", "", ""),   // lowest ranked: makes way
		plFact("x", "t9", "", ""),   // below the cut, unlinked
		plFact("y", "t5", "t1", ""), // child of a
		plFact("z", "t6", "", "u1"), // same tool call as c
		plFact("w", "", "t1", ""),   // linked but no turn_id: skipped
	}
	pl := &ParentLink{Anchors: 3, Span: 1, ExtraPct: 100}
	got, admitted := admitParentLinked(nil, ranked, 4, pl)
	want := []string{"a", "y", "b", "c"}
	if g := plIDs(got); len(g) != 4 || g[0] != want[0] || g[1] != want[1] || g[2] != want[2] || g[3] != want[3] {
		t.Fatalf("got %v, want %v", g, want)
	}
	if len(admitted) != 1 || admitted[0] != "y" {
		t.Fatalf("admitted %v", admitted)
	}
	got, admitted = admitParentLinked(nil, ranked, 6, pl)
	if g := plIDs(got); len(admitted) != 1 || g[3] != "z" || g[5] != "x" {
		t.Fatalf("budget 6: %v %v", g, admitted)
	}
	// Nothing below the cut: the list is the budget's prefix.
	got, admitted = admitParentLinked(nil, ranked[:3], 4, pl)
	if len(got) != 3 || admitted != nil {
		t.Fatalf("short list: %v %v", plIDs(got), admitted)
	}
	// Off: cut to the budget only.
	got, admitted = admitParentLinked(nil, ranked, 4, nil)
	if len(got) != 4 || admitted != nil || got[3].ID != "d" {
		t.Fatalf("off: %v %v", plIDs(got), admitted)
	}
}
