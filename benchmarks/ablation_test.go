package benchmarks

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// makeItems builds n items of the given type with distinct ids, enough to
// exercise sampling without touching the real corpus.
func makeItems(qtype string, n int) []longMemEvalItem {
	out := make([]longMemEvalItem, n)
	for i := range out {
		out[i] = longMemEvalItem{
			QuestionID:   qtype + "-" + string(rune('a'+i%26)) + string(rune('a'+i/26)),
			QuestionType: qtype,
		}
	}
	return out
}

// TestStratifiedSampleCoversEveryType pins the bug that made a 20-question
// smoke run look like a 100% result: the corpus is grouped by question type,
// so a head slice samples one category and calls it the benchmark.
func TestStratifiedSampleCoversEveryType(t *testing.T) {
	var items []longMemEvalItem
	items = append(items, makeItems("temporal-reasoning", 133)...)
	items = append(items, makeItems("multi-session", 133)...)
	items = append(items, makeItems("knowledge-update", 78)...)
	items = append(items, makeItems("single-session-user", 70)...)
	items = append(items, makeItems("single-session-assistant", 56)...)
	items = append(items, makeItems("single-session-preference", 30)...)

	got := stratifiedSample(items, 150)

	seen := map[string]int{}
	for _, it := range got {
		seen[it.QuestionType]++
	}
	if len(seen) != 6 {
		t.Fatalf("sampled %d types, want all 6: %v", len(seen), seen)
	}
	// A head slice of the same size would be a single type.
	head := items[:150]
	headTypes := map[string]bool{}
	for _, it := range head {
		headTypes[it.QuestionType] = true
	}
	if len(headTypes) >= len(seen) {
		t.Errorf("head slice covered %d types and the sample %d — the sample should be strictly broader", len(headTypes), len(seen))
	}
	if len(got) < 140 || len(got) > 160 {
		t.Errorf("sample size = %d, want ~150", len(got))
	}
	// Proportionality: the largest group should contribute more than the smallest.
	if seen["temporal-reasoning"] <= seen["single-session-preference"] {
		t.Errorf("sample is not proportional: temporal=%d preference=%d", seen["temporal-reasoning"], seen["single-session-preference"])
	}
}

// TestStratifiedSampleIsDeterministic: every arm of an ablation must see the
// same questions, or the comparison between arms measures the sample.
func TestStratifiedSampleIsDeterministic(t *testing.T) {
	items := append(makeItems("a", 40), makeItems("b", 60)...)

	first := stratifiedSample(items, 25)
	second := stratifiedSample(items, 25)

	if len(first) != len(second) {
		t.Fatalf("sizes differ: %d vs %d", len(first), len(second))
	}
	for i := range first {
		if first[i].QuestionID != second[i].QuestionID {
			t.Fatalf("sample differs at %d: %q vs %q", i, first[i].QuestionID, second[i].QuestionID)
		}
	}
}

func TestStratifiedSampleKeepsRareTypes(t *testing.T) {
	items := append(makeItems("common", 495), makeItems("rare", 5)...)

	got := stratifiedSample(items, 10)

	var rare int
	for _, it := range got {
		if it.QuestionType == "rare" {
			rare++
		}
	}
	if rare == 0 {
		t.Error("rare type dropped entirely; a stratified sample should keep at least one")
	}
}

// TestAllFactsForItemTakesEveryTurn is the long-context arm's core promise:
// the model is given the whole transcript, not a selection from it.
func TestAllFactsForItemTakesEveryTurn(t *testing.T) {
	item := longMemEvalItem{
		HaystackSessionIDs: []string{"s1", "s2"},
		HaystackDates:      []string{"2026/01/02 (Fri) 09:00", "2026/01/09 (Fri) 09:00"},
		HaystackSessions: [][]lmeTurn{
			{{Role: "user", Content: "I adopted a cat"}, {Role: "assistant", Content: "Congratulations"}},
			{{Role: "user", Content: "the cat sheds a lot"}},
		},
	}

	facts := allFactsForItem(item)

	if len(facts) != 3 {
		t.Fatalf("got %d facts, want 3 (every turn of every session)", len(facts))
	}
	if facts[0].Source != types.SourceUser {
		t.Errorf("turn 0 source = %v, want user", facts[0].Source)
	}
	if facts[1].Source != types.SourceLLM {
		t.Errorf("turn 1 source = %v, want llm", facts[1].Source)
	}
	if facts[0].Metadata["session_id"] != "s1" || facts[2].Metadata["session_id"] != "s2" {
		t.Errorf("session ids not carried: %q, %q", facts[0].Metadata["session_id"], facts[2].Metadata["session_id"])
	}
	if facts[0].Timestamp.Equal(facts[2].Timestamp) {
		t.Error("both sessions got the same timestamp; per-session dates should differ")
	}
}

// TestAllFactsForItemToleratesRaggedInput: the loader has no guarantee that
// the three parallel haystack arrays are the same length, and a panic here
// would take down a run that costs real money.
func TestAllFactsForItemToleratesRaggedInput(t *testing.T) {
	item := longMemEvalItem{
		HaystackSessionIDs: []string{"s1", "s2", "s3"},
		HaystackDates:      []string{"2026/01/02 (Fri) 09:00"},
		HaystackSessions:   [][]lmeTurn{{{Role: "user", Content: "only session"}}},
	}

	facts := allFactsForItem(item)

	if len(facts) != 1 {
		t.Errorf("got %d facts, want 1 — extra ids without sessions should be ignored", len(facts))
	}
}

func TestAblationModesAreOffByDefault(t *testing.T) {
	t.Setenv("SHMEM_TEST_STUDY_NO_CONTEXT", "")
	t.Setenv("SHMEM_TEST_STUDY_FULL_CONTEXT", "")

	if shmemOffMode() {
		t.Error("no-context mode on with the env var empty")
	}
	if fullContextMode() {
		t.Error("full-context mode on with the env var empty")
	}

	t.Setenv("SHMEM_TEST_STUDY_FULL_CONTEXT", "1")
	if !fullContextMode() {
		t.Error("full-context mode off with the env var set to 1")
	}
	if shmemOffMode() {
		t.Error("the two ablation switches are not independent")
	}
}
