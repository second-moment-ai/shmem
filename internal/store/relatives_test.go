package store

import (
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func relativeIDs(t *testing.T, s *FactStore, maxChildren int, ids ...string) map[string][]string {
	t.Helper()
	in := make([]types.FactID, len(ids))
	for i, id := range ids {
		in[i] = types.FactID(id)
	}
	got, err := s.MessageRelatives(in, maxChildren)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[string][]string, len(got))
	for id, rel := range got {
		out[string(id)] = idStrings(rel)
	}
	return out
}

// MessageRelatives gives each fact's Parent, then its Children, except a
// subagent's roots under the call that spawned it; facts with no node
// (loose, unknown) have no entry.
func TestMessageRelatives_MatchesParentAndChildren(t *testing.T) {
	s := newTestStore(t)
	buildTree(t, s)
	all := []string{"p1", "t1", "sub1", "sub2", "agent", "r1", "p2", "loose", "unknown"}
	got := relativeIDs(t, s, 10, all...)
	want := map[string][]string{
		"p1":    {"t1"},
		"t1":    {"p1", "agent"},
		"sub1":  {"agent", "sub2"},
		"sub2":  {"sub1"},
		"agent": {"t1", "r1"}, // not sub1: subagent roots are not read as children
		"r1":    {"agent", "p2"},
		"p2":    {"r1"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("MessageRelatives = %v\nwant %v", got, want)
	}
	// Each entry agrees with Parent and Children.
	for id, rel := range got {
		p, err := s.Parent(types.FactID(id))
		if err != nil {
			t.Fatal(err)
		}
		kids, err := s.Children(types.FactID(id))
		if err != nil {
			t.Fatal(err)
		}
		var exp []string
		if p != "" {
			exp = append(exp, string(p))
		}
		for _, c := range idStrings(kids) {
			if !(id == "agent" && c == "sub1") {
				exp = append(exp, c)
			}
		}
		if !reflect.DeepEqual(rel, exp) {
			t.Errorf("%s: MessageRelatives %v, Parent+Children %v", id, rel, exp)
		}
	}

	// maxChildren 0 reads parents only.
	parents := relativeIDs(t, s, 0, all...)
	if want := map[string][]string{"t1": {"p1"}, "sub1": {"agent"}, "sub2": {"sub1"}, "agent": {"t1"},
		"r1": {"agent"}, "p2": {"r1"}}; !reflect.DeepEqual(parents, want) {
		t.Errorf("parents only = %v, want %v", parents, want)
	}
}

// parent_fact_id wins over the parent message, as in Parent; children
// found by parent_fact_id and by parent message are merged in capture
// order, each once, and capped.
func TestMessageRelatives_ParentFactAndChildCap(t *testing.T) {
	s := newTestStore(t)
	addMsgFact(t, s, "root", types.SourceUser, 0, types.MetaMessageID, "u1")
	addMsgFact(t, s, "other", types.SourceUser, 1, types.MetaMessageID, "u0")
	// Its parent message is u0 (other), but parent_fact_id names root.
	addMsgFact(t, s, "c1", types.SourceLLM, 2, types.MetaMessageID, "a1", types.MetaParentMessageID, "u0",
		types.MetaParentFactID, "root")
	addMsgFact(t, s, "c2", types.SourceLLM, 3, types.MetaMessageID, "a2", types.MetaParentMessageID, "u1")
	addMsgFact(t, s, "c3", types.SourceLLM, 4, types.MetaMessageID, "a3", types.MetaParentMessageID, "u1",
		types.MetaParentFactID, "root")
	addMsgFact(t, s, "c4", types.SourceLLM, 5, types.MetaMessageID, "a4", types.MetaParentMessageID, "u1")

	got := relativeIDs(t, s, 10, "c1", "root")
	if want := []string{"root"}; !reflect.DeepEqual(got["c1"], want) {
		t.Errorf("c1 = %v, want %v", got["c1"], want)
	}
	if want := []string{"c1", "c2", "c3", "c4"}; !reflect.DeepEqual(got["root"], want) {
		t.Errorf("root = %v, want %v", got["root"], want)
	}
	if got, want := relativeIDs(t, s, 2, "root")["root"], []string{"c1", "c2"}; !reflect.DeepEqual(got, want) {
		t.Errorf("root capped = %v, want %v", got, want)
	}
	// A parent_fact_id naming a deleted fact falls back to the parent
	// message.
	if _, err := s.Delete("root"); err != nil {
		t.Fatal(err)
	}
	if got, want := relativeIDs(t, s, 0, "c1")["c1"], []string{"other"}; !reflect.DeepEqual(got, want) {
		t.Errorf("c1 after delete = %v, want %v", got, want)
	}
}

// A store with no message keys answers nothing, and no ids asks nothing.
func TestMessageRelatives_NoNodes(t *testing.T) {
	s := newTestStore(t)
	addSessionFact(t, s, "a", "S", 0)
	addSessionFact(t, s, "b", "S", 1)
	if got := relativeIDs(t, s, 5, "a", "b"); len(got) != 0 {
		t.Errorf("got %v, want nothing", got)
	}
	if got, err := s.MessageRelatives(nil, 5); err != nil || got != nil {
		t.Errorf("no ids: %v, %v", got, err)
	}
}

// More than one chunk: every fact is answered, a repeated id once.
func TestMessageRelatives_ManyChunks(t *testing.T) {
	s := newTestStore(t)
	n := 2*messageLookupChunk + 7
	ids := make([]string, 0, n+1)
	for i := 0; i < n; i++ {
		id := fmt.Sprintf("f%03d", i)
		kv := []string{types.MetaMessageID, fmt.Sprintf("m%03d", i)}
		if i > 0 {
			kv = append(kv, types.MetaParentMessageID, fmt.Sprintf("m%03d", i-1))
		}
		addMsgFact(t, s, id, types.SourceLLM, i, kv...)
		ids = append(ids, id)
	}
	ids = append(ids, ids[0])
	got := relativeIDs(t, s, 3, ids...)
	if len(got) != n {
		t.Fatalf("answered for %d facts, want %d", len(got), n)
	}
	for i := 0; i < n; i++ {
		var want []string
		if i > 0 {
			want = append(want, fmt.Sprintf("f%03d", i-1))
		}
		if i < n-1 {
			want = append(want, fmt.Sprintf("f%03d", i+1))
		}
		if id := fmt.Sprintf("f%03d", i); !reflect.DeepEqual(got[id], want) {
			t.Errorf("%s = %v, want %v", id, got[id], want)
		}
	}
}

// Every statement MessageRelatives runs is index lookups: none scans
// facts or fact_message, or reads a whole session.
func TestMessageRelatives_Indexed(t *testing.T) {
	s := newTestStore(t)
	buildTree(t, s)
	nodes := []MessageNode{
		{ID: "x", Session: "S", MessageID: "m1", ParentMessageID: "m0", ParentToolUseID: "toolu_1", ParentFactID: "p"},
		{ID: "y", Session: "T", MessageID: "m2"},
	}
	relQ, relArgs := messageRelativesQuery(nodes, 5)
	for _, c := range []struct {
		q    string
		args []any
	}{
		{messageNodesQuery(2), []any{"x", "y"}},
		{relQ, relArgs},
	} {
		rows, err := s.db.Query("EXPLAIN QUERY PLAN "+c.q, c.args...)
		if err != nil {
			t.Fatal(err)
		}
		var plan []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				t.Fatal(err)
			}
			plan = append(plan, detail)
		}
		rows.Close()
		for _, d := range plan {
			for _, table := range []string{"SCAN facts", "SCAN f", "SCAN fact_message", "SCAN m"} {
				if d == table || strings.HasPrefix(d, table+" ") {
					t.Errorf("plan scans a table: %q in %v", d, plan)
				}
			}
			if strings.HasSuffix(d, "(session=?)") {
				t.Errorf("plan reads a whole session: %q in %v", d, plan)
			}
		}
	}
}
