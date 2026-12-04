package qa

import (
	"strconv"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSplitRelPick(t *testing.T) {
	piece := func(id, parent string, i int, text string) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: text + strings.Repeat(" filler", 300)[len(text):],
			Metadata: map[string]string{db.SplitParentKey: parent, db.SplitPieceKey: strconv.Itoa(i)}}
	}
	// The parent has four pieces; recall ranked only the first. The
	// question's rare term sits in the third, a rewrite's in the fourth.
	all := []types.Fact{
		piece("p0", "P", 0, "setup notes"),
		piece("p1", "P", 1, "more setup"),
		piece("p2", "P", 2, "the zorblax migration failed"),
		piece("p3", "P", 3, "rollback quuxify plan"),
	}
	ranked := []types.Fact{{ID: "f", Content: "plain migration note"}, all[0]}
	pieces := func(parent types.FactID) []types.Fact {
		if parent != "P" {
			t.Fatalf("pieces(%s)", parent)
		}
		return all
	}
	ids := func(fs []types.Fact) string {
		var s []string
		for _, f := range fs {
			s = append(s, string(f.ID))
		}
		return strings.Join(s, ",")
	}
	q := relQuery{question: "why did the zorblax migration fail", rewrites: []string{"quuxify rollback"}, weight: 0.5}
	size := len(all[0].Content)

	// Room for two pieces: the two that match, in piece order, behind f.
	sg := &SplitGroup{Chars: 2*size + 10, Relevant: true}
	if got := ids(sg.pickRelevant(q, ranked, pieces)); got != "f,p2,p3" {
		t.Fatalf("pick = %s", got)
	}
	// Room for one: the question's match beats the rewrite's.
	sg.Chars = size
	if got := ids(sg.pickRelevant(q, ranked, pieces)); got != "f,p2" {
		t.Fatalf("pick one = %s", got)
	}
	// A large rank weight brings back the ranked piece.
	sg.RankWeight = 5
	if got := ids(sg.pickRelevant(q, ranked, pieces)); got != "f,p0" {
		t.Fatalf("pick ranked = %s", got)
	}
	// Without a piece source only ranked pieces compete.
	sg.RankWeight = 0
	if got := ids(sg.pickRelevant(q, ranked, nil)); got != "f,p0" {
		t.Fatalf("pick no source = %s", got)
	}

	if sg, err := ParseSplitRel("4000:0.5"); err != nil || sg.Chars != 4000 || !sg.Relevant || sg.RankWeight != 0.5 {
		t.Fatalf("ParseSplitRel = %+v, %v", sg, err)
	}
	if sg, err := ParseSplitRel(""); err != nil || sg != nil {
		t.Fatalf("ParseSplitRel(empty) = %+v, %v", sg, err)
	}
	for _, bad := range []string{"0", "x", "4000:-1", "4000:1:2"} {
		if _, err := ParseSplitRel(bad); err == nil {
			t.Fatalf("ParseSplitRel(%q) succeeded", bad)
		}
	}
}
