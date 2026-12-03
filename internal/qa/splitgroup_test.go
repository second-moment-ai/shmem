package qa

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSplitGroupPick(t *testing.T) {
	piece := func(id, parent string, i, chars int) types.Fact {
		return types.Fact{ID: types.FactID(id), Content: strings.Repeat("x", chars),
			Metadata: map[string]string{db.SplitParentKey: parent, db.SplitPieceKey: string(rune('0' + i))}}
	}
	ranked := []types.Fact{
		piece("p2", "P", 2, 2500),
		{ID: "f", Content: "plain"},
		piece("p0", "P", 0, 1500),
		piece("p1", "P", 1, 3000),
	}
	sg := &SplitGroup{Chars: 4000}
	got := sg.pick(ranked)
	var ids []string
	for _, f := range got {
		ids = append(ids, string(f.ID))
	}
	if strings.Join(ids, ",") != "p0,p2,f" {
		t.Fatalf("pick = %v", ids)
	}
	if n := sg.entries(got, 1); n != 2 {
		t.Fatalf("entries(1) = %d", n)
	}
	if n := (*SplitGroup)(nil).entries(got, 1); n != 1 {
		t.Fatalf("nil entries = %d", n)
	}
	if _, err := ParseSplitGroup("0"); err == nil {
		t.Fatal("ParseSplitGroup(0) succeeded")
	}
	if v, err := ParseSplitPool("1.35"); err != nil || v != 1.35 {
		t.Fatalf("ParseSplitPool = %v, %v", v, err)
	}
}
