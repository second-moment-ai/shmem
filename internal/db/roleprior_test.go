package db

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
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

func TestRolePriorToolSessions(t *testing.T) {
	memDB := traceDBCases()[0].open(t)
	add := func(src types.Source, sid, content string) types.FactID {
		t.Helper()
		meta := map[string]string{}
		if sid != "" {
			meta["session_id"] = sid
		}
		id, err := memDB.InsertFact(types.Fact{Content: content, Source: src, Timestamp: traceBase, Metadata: meta})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	agentUser := add(types.SourceUser, "agent", "please fix the walrus parser")
	agentTool := add(types.SourceTool, "agent", "walrus parser test output")
	chatUser := add(types.SourceUser, "chat", "thinking about the walrus parser design")
	looseUser := add(types.SourceUser, "", "walrus parser idea without a session")

	scope, err := memDB.Store.FactIDsInSessionsWithSource(types.SourceTool)
	if err != nil {
		t.Fatal(err)
	}
	if len(scope) != 2 || !scope[agentUser] || !scope[agentTool] {
		t.Fatalf("tool-session facts %v", scope)
	}

	p, err := ParseRolePrior("tool-sessions,user=0.5,tool=3")
	if err != nil || !p.ToolSessions || p.String() != "tool-sessions,tool=3,user=0.5" {
		t.Fatalf("parse: %+v %v", p, err)
	}
	tr := &RecallTrace{}
	if _, err := memDB.Recall("walrus parser", 4, 0, RecallOptions{Trace: tr, Experiment: &RecallExperiment{RolePrior: p}}); err != nil {
		t.Fatal(err)
	}
	want := map[types.FactID]float64{agentUser: 0.5, agentTool: 3, chatUser: 2, looseUser: 2}
	seen := 0
	for _, h := range tr.Keyword.Hits {
		w, ok := want[h.ID]
		if !ok {
			continue
		}
		seen++
		if got := h.Score / h.Normalized; got < w-1e-9 || got > w+1e-9 {
			t.Errorf("fact %s: weight %v, want %v", h.ID, got, w)
		}
	}
	if seen != len(want) {
		t.Fatalf("saw %d of %d facts", seen, len(want))
	}
}
