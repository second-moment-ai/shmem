package db

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseSplitFacts(t *testing.T) {
	if sf, err := ParseSplitFacts(""); err != nil || sf != nil {
		t.Fatalf("empty: %v %v", sf, err)
	}
	sf, err := ParseSplitFacts("4000:200")
	if err != nil || sf.Chars != 4000 || sf.Overlap != 200 {
		t.Fatalf("4000:200: %+v %v", sf, err)
	}
	for _, bad := range []string{"0", "x", "100:50", "100:-1", "1:2:3"} {
		if _, err := ParseSplitFacts(bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
}

func TestSplitContentBoundaries(t *testing.T) {
	para := strings.Repeat("word ", 30) // 150 bytes
	content := para + "\n\n" + para + "\n" + para + " " + strings.Repeat("x", 500)
	sf := &SplitFacts{Chars: 200}
	pieces := sf.SplitContent(content)
	if len(pieces) < 3 {
		t.Fatalf("want several pieces, got %d", len(pieces))
	}
	for i, p := range pieces {
		if len(p) > 200 {
			t.Errorf("piece %d has %d bytes", i, len(p))
		}
	}
	if pieces[0] != strings.TrimSpace(para) {
		t.Errorf("first piece should end at the paragraph break")
	}
	joined := strings.Join(pieces, "")
	if strings.Count(joined, "x") != 500 {
		t.Errorf("text lost: %d x of 500", strings.Count(joined, "x"))
	}
	if got := sf.SplitContent("short"); len(got) != 1 || got[0] != "short" {
		t.Errorf("short content: %q", got)
	}
}

func TestSplitContentOverlap(t *testing.T) {
	content := strings.Repeat("alpha beta gamma delta ", 100)
	sf := &SplitFacts{Chars: 300, Overlap: 60}
	pieces := sf.SplitContent(content)
	for i := 1; i < len(pieces); i++ {
		prev := pieces[i-1]
		if !strings.Contains(prev, pieces[i][:20]) {
			t.Errorf("piece %d does not repeat the end of piece %d", i, i-1)
		}
	}
	for i, p := range pieces {
		if len(p) > 300 {
			t.Errorf("piece %d has %d bytes", i, len(p))
		}
	}
}

func TestSplitKeepsMetadata(t *testing.T) {
	f := types.Fact{ID: types.NewFactID(), Content: strings.Repeat("a b c ", 100), Source: types.SourceUser,
		Project: "p", Metadata: map[string]string{"session_id": "s", "turn_id": "t"}}
	sf := &SplitFacts{Chars: 100}
	ps := sf.Split(f)
	if len(ps) < 2 {
		t.Fatalf("want pieces, got %d", len(ps))
	}
	again := sf.Split(f)
	for i, p := range ps {
		if p.Metadata["session_id"] != "s" || p.Metadata["turn_id"] != "t" || p.Project != "p" || p.Source != types.SourceUser {
			t.Errorf("piece %d lost fields: %+v", i, p)
		}
		if p.Metadata[SplitParentKey] != string(f.ID) || p.Metadata[SplitPieceKey] == "" {
			t.Errorf("piece %d lacks split keys", i)
		}
		if p.ID == f.ID || p.ID != again[i].ID {
			t.Errorf("piece %d id not derived reproducibly", i)
		}
	}
	if f.Metadata[SplitParentKey] != "" {
		t.Error("split changed the fact's own metadata")
	}
}

func TestInsertBatchSplits(t *testing.T) {
	mdb, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), DefaultMemoryConfig())
	if err != nil {
		t.Fatal(err)
	}
	defer mdb.Close()
	mdb.SetSplitFacts(&SplitFacts{Chars: 100})
	ids, err := mdb.InsertBatch([]types.Fact{{Content: strings.Repeat("one two ", 50), Source: types.SourceUser}, {Content: "short", Source: types.SourceUser}})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) < 3 {
		t.Fatalf("want pieces stored, got %d ids", len(ids))
	}
	if n, _ := mdb.Len(); n != len(ids) {
		t.Fatalf("store holds %d facts, want %d", n, len(ids))
	}
}
