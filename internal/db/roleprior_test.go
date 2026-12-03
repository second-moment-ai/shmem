package db

import (
	"testing"
)

func TestParseRolePrior(t *testing.T) {
	if p, err := ParseRolePrior(""); p != nil || err != nil {
		t.Fatalf("empty: %v %v", p, err)
	}
	p, err := ParseRolePrior("equal")
	if err != nil || p.InverseShare != 0 || len(p.Weights) != 0 || p.String() != "equal" {
		t.Fatalf("equal: %+v %v", p, err)
	}
	p, err = ParseRolePrior("inverse-share:0.5, user=1.5")
	if err != nil || p.InverseShare != 0.5 || p.Weights["user"] != 1.5 || p.String() != "inverse-share:0.5,user=1.5" {
		t.Fatalf("mixed: %+v %v", p, err)
	}
	p, err = ParseRolePrior("tool-stores,user=0.5")
	if err != nil || !p.ToolStores || p.String() != "tool-stores,user=0.5" {
		t.Fatalf("tool-stores: %+v %v", p, err)
	}
	if p, _ := ParseRolePrior("tool-stores"); p.String() != "tool-stores,equal" {
		t.Fatalf("tool-stores alone: %q", p.String())
	}
	for _, bad := range []string{"user=0", "user=x", "inverse-share:-1", "boost"} {
		if _, err := ParseRolePrior(bad); err == nil {
			t.Fatalf("%q: want error", bad)
		}
	}
}

func TestRolePriorScoring(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	seedTraceStore(t, memDB)
	q := "what did I do recently with parquet since then"
	run := func(x *RecallExperiment) *RecallTrace {
		tr := &RecallTrace{}
		if _, err := memDB.Recall(q, 7, 0, RecallOptions{Trace: tr, Experiment: x}); err != nil {
			t.Fatal(err)
		}
		return tr
	}
	off := run(&RecallExperiment{NoUserBoost: true})
	// "equal" scores exactly as the boost removed.
	eq := run(&RecallExperiment{RolePrior: &RolePrior{Weights: map[string]float64{}}})
	for i, h := range off.Keyword.Hits {
		if eq.Keyword.Hits[i].Score != h.Score {
			t.Fatalf("hit %d: equal score %v, want %v", i, eq.Keyword.Hits[i].Score, h.Score)
		}
	}
	// A user weight of 2 is production's boost.
	base := run(nil)
	two := run(&RecallExperiment{RolePrior: &RolePrior{Weights: map[string]float64{"user": 2}}})
	for i, h := range base.Keyword.Hits {
		if two.Keyword.Hits[i].Score != h.Score {
			t.Fatalf("hit %d: user=2 score %v, want %v", i, two.Keyword.Hits[i].Score, h.Score)
		}
	}
	// tool-stores leaves a store without tool facts at production.
	if hasTool, _ := memDB.Store.HasSource("tool"); !hasTool {
		ts := run(&RecallExperiment{RolePrior: &RolePrior{ToolStores: true, Weights: map[string]float64{"user": 0.5}}})
		for i, h := range base.Keyword.Hits {
			if ts.Keyword.Hits[i].Score != h.Score {
				t.Fatalf("hit %d: tool-stores score %v, want %v", i, ts.Keyword.Hits[i].Score, h.Score)
			}
		}
	}
	// Inverse share gives the commonest role 1 and every weight >= 1.
	w := (&RolePrior{InverseShare: 1}).resolve(memDB.Store)
	one := false
	for _, x := range w {
		if x < 1 {
			t.Fatalf("weight %v < 1", x)
		}
		one = one || x == 1
	}
	if len(w) == 0 || !one {
		t.Fatalf("weights %v", w)
	}
}
