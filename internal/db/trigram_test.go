package db

import (
	"fmt"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Trigrams are lowercased, taken within tokens only, and the sentence
// punctuation around a token is dropped while separators inside it stay.
func TestTrigramsOf(t *testing.T) {
	got := trigramsOf(`Ab-c "xy" (Q?`, nil)
	want := map[uint32]struct{}{}
	for _, s := range []string{"ab-", "b-c"} {
		want[uint32(s[0])<<16|uint32(s[1])<<8|uint32(s[2])] = struct{}{}
	}
	if len(got) != len(want) {
		t.Fatalf("got %d trigrams, want %d", len(got), len(want))
	}
	for k := range want {
		if _, ok := got[k]; !ok {
			t.Errorf("missing trigram %x", k)
		}
	}
}

// A rare fragment outweighs common letter runs: the one fact holding the
// rare part of a query ranks first though many facts share more common
// trigrams with it.
func TestTrigramIndexRarity(t *testing.T) {
	var facts []types.Fact
	for i := range 40 {
		facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("c%02d", i)), Content: "the handler config was updated again"})
	}
	facts = append(facts, types.Fact{ID: "rare", Content: "zqxwvk-7731 noted"})
	var ti trigramIndex
	ti.build(facts)
	res := ti.query("which handler config mentions zqxwvk", 5, nil)
	if len(res) == 0 || res[0].FactID != "rare" {
		t.Fatalf("top = %v, want the rare fragment's fact first", res)
	}
	if res[0].Score != 1 {
		t.Errorf("top score %v, want 1", res[0].Score)
	}
	for _, sf := range ti.query("zqxwvk", 5, map[types.FactID]bool{"c01": true}) {
		if sf.FactID == "rare" {
			t.Errorf("allowed set not applied: %v", sf)
		}
	}
	if got := ti.query("zz", 5, nil); len(got) != 0 {
		t.Errorf("query without trigrams returned %v", got)
	}
}

// With TrigramWeight set, a fact that shares only an identifier fragment
// with the query (no whole word, so the keyword index cannot find it) joins
// the recall under rank fusion; without it the fact is not returned. The
// window still applies.
func TestRecallTrigramCandidates(t *testing.T) {
	cfg := DefaultMemoryConfig()
	cfg.FullScanThreshold = 10 // capped path: only indexed candidates are ranked
	memDB, err := NewMemoryDB(t.TempDir(), llm.NewMockLLM(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	insert := func(content string, ts time.Time) types.FactID {
		t.Helper()
		id, err := memDB.InsertFact(types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: ts, Metadata: map[string]string{}})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	for i := range 30 {
		insert(fmt.Sprintf("routine note number %d about lunch", i), base.Add(time.Duration(i)*time.Minute))
	}
	target := insert("moved the loader into pkg/quuxloader_v2/main.go", base.Add(time.Hour))

	has := func(res types.RecallResult) bool {
		for _, f := range res.Facts {
			if f.ID == target {
				return true
			}
		}
		return false
	}
	q := "lunch notes near xloader"
	off, err := memDB.Recall(q, 5, 0, RecallOptions{Experiment: &RecallExperiment{Fusion: "rrf"}})
	if err != nil {
		t.Fatal(err)
	}
	if has(off) {
		t.Fatal("keyword index alone found the fragment; the test does not exercise the trigram source")
	}
	tr := &RecallTrace{}
	on, err := memDB.Recall(q, 5, 0, RecallOptions{Experiment: &RecallExperiment{Fusion: "rrf", TrigramWeight: 1}, Trace: tr})
	if err != nil {
		t.Fatal(err)
	}
	if !has(on) {
		t.Fatalf("trigram source did not bring in the fragment's fact: comb %s tri %+v pre %+v", tr.Combination, tr.Trigram, tr.PreExpansion)
	}
	if tr.Trigram == nil || tr.Trigram.Total == 0 {
		t.Error("trace has no trigram ranking")
	}
	facts, postings, trigrams, _ := memDB.TrigramIndexStats()
	if facts != 31 || postings == 0 || trigrams == 0 {
		t.Errorf("stats = %d facts, %d postings, %d trigrams", facts, postings, trigrams)
	}
	// A window that excludes the fact keeps it out.
	got, _, err := memDB.trigramCandidates(q, 10, 31, store.TimeWindow{Before: base.Add(30 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	for _, sf := range got {
		if sf.FactID == target {
			t.Error("window not applied to trigram candidates")
		}
	}
}
