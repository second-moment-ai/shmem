package qa

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseRoleRank(t *testing.T) {
	if r, err := ParseRoleRank(""); r != nil || err != nil {
		t.Fatalf("empty: %v %v", r, err)
	}
	r, err := ParseRoleRank("300:50:user=0.5,llm=0.75,tool-stores")
	if err != nil || r.N != 300 || r.Scale != 50 || !r.ToolStores || r.Weights["user"] != 0.5 || r.Weights["llm"] != 0.75 {
		t.Fatalf("parse: %+v %v", r, err)
	}
	for _, bad := range []string{"300:50", "1:50:user=1", "300:0:user=1", "300:50:user=0", "300:50:boost", "300:50:tool-stores"} {
		if _, err := ParseRoleRank(bad); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}

func TestRoleRankApply(t *testing.T) {
	facts := []types.Fact{
		{ID: "a", Source: types.SourceUser, Content: "a"},
		{ID: "b", Source: types.SourceLLM, Content: "b"},
		{ID: "c", Source: types.SourceTool, Content: "c"},
		{ID: "d", Source: types.SourceUser, Content: "d"},
	}
	ids := func(fs []types.Fact) string {
		s := ""
		for _, f := range fs {
			s += string(f.ID)
		}
		return s
	}
	// Equal weights keep the order.
	r := &RoleRank{N: 4, Scale: 1, Weights: map[string]float64{"user": 1}}
	if got := ids(r.apply(nil, facts)); got != "abcd" {
		t.Fatalf("equal weights: %s", got)
	}
	// A large scale sorts by role weight, stable within a role.
	r = &RoleRank{N: 4, Scale: 10000, Weights: map[string]float64{"user": 0.5, "llm": 0.75}}
	if got := ids(r.apply(nil, facts)); got != "cbad" {
		t.Fatalf("large scale: %s", got)
	}
	// Facts below N keep their place.
	r = &RoleRank{N: 2, Scale: 10000, Weights: map[string]float64{"user": 0.5}}
	if got := ids(r.apply(nil, facts)); got != "bacd" {
		t.Fatalf("below n: %s", got)
	}
	// tool-stores leaves a store it cannot read unchanged.
	r = &RoleRank{N: 4, Scale: 10000, Weights: map[string]float64{"user": 0.5}, ToolStores: true}
	if got := ids(r.apply(nil, facts)); got != "abcd" {
		t.Fatalf("tool-stores: %s", got)
	}
}
