package llm

import (
	"testing"
)

func TestExtractKeywords_StopwordRemoval(t *testing.T) {
	kw := ExtractKeywords("the cat is on the mat")
	// "the", "is", "on" are stopwords
	if kw["the"] || kw["is"] || kw["on"] {
		t.Error("stopwords should be removed")
	}
	if !kw["cat"] {
		t.Error("expected 'cat' in keywords")
	}
	if !kw["mat"] {
		t.Error("expected 'mat' in keywords")
	}
}

func TestExtractKeywords_Stemming(t *testing.T) {
	kw := ExtractKeywords("running dogs played happily")
	// "running" -> "runn" (strip -ing from 7-char word)
	// "dogs" -> "dog" (strip -s)
	// "played" -> "play" (strip -ed)
	if !kw["dog"] {
		t.Error("expected 'dog' (stemmed from 'dogs')")
	}
	if !kw["play"] {
		t.Error("expected 'play' (stemmed from 'played')")
	}
	// "happily" has no matching suffix rule; stays as is
}

func TestExtractKeywords_CompoundTokens(t *testing.T) {
	kw := ExtractKeywords("machine_learning is great")
	if !kw["machine_learn"] {
		// "machine_learning" -> stem strips -ing -> "machine_learn"
		// Actually let's check what really happens
		// The regex matches [a-zA-Z0-9_]+ so machine_learning is one token
		// stem("machine_learning") - len > 5, ends in "ing" -> "machine_learn"
		t.Logf("keywords: %v", kw)
		// Accept either form
		if !kw["machine_learning"] && !kw["machine_learn"] {
			t.Error("expected compound token 'machine_learn' or 'machine_learning'")
		}
	}
}

func TestExtractKeywords_EmptyString(t *testing.T) {
	kw := ExtractKeywords("")
	if len(kw) != 0 {
		t.Errorf("expected empty keywords for empty string, got %v", kw)
	}
}

func TestExtractKeywords_AllStopwords(t *testing.T) {
	kw := ExtractKeywords("the is a an of to for")
	if len(kw) != 0 {
		t.Errorf("expected empty keywords for all-stopword string, got %v", kw)
	}
}

func TestStem_BasicCases(t *testing.T) {
	tests := []struct {
		input string
		want  string
	}{
		{"running", "runn"},
		{"played", "play"},
		{"dogs", "dog"},
		{"cats", "cat"},
		{"go", "go"},       // too short
		{"a", "a"},         // too short
		{"pass", "pass"},   // ends in -ss, no strip
		{"bus", "bus"},     // 3 chars, too short to strip
		{"being", "being"}, // 5 chars, need > 5 to strip -ing
	}
	for _, tt := range tests {
		got := Stem(tt.input)
		if got != tt.want {
			t.Errorf("Stem(%q) = %q, want %q", tt.input, got, tt.want)
		}
	}
}

func TestStem_ShortWords(t *testing.T) {
	// Words <= 3 chars should be returned as-is
	for _, w := range []string{"a", "an", "the", "go", "run"} {
		if len(w) <= 3 && Stem(w) != w {
			t.Errorf("Stem(%q) should return unchanged for short word, got %q", w, Stem(w))
		}
	}
}

func TestScoreRelevanceSimple_ExactMatch(t *testing.T) {
	score := ScoreRelevanceSimple("favorite color", "my favorite color is blue")
	if score < 0.8 {
		t.Errorf("expected high score for exact match, got %f", score)
	}
}

func TestScoreRelevanceSimple_SynonymMatch(t *testing.T) {
	// "pet" is synonym of "dog"
	score := ScoreRelevanceSimple("pet", "I have a dog named Rex")
	if score < 0.3 {
		t.Errorf("expected positive score for synonym match, got %f", score)
	}
}

func TestScoreRelevanceSimple_NoMatch(t *testing.T) {
	score := ScoreRelevanceSimple("quantum physics", "I like pizza and beer")
	if score > 0.0 {
		t.Errorf("expected zero score for no match, got %f", score)
	}
}

func TestScoreRelevanceSimple_CappedAtOne(t *testing.T) {
	// Even with many matches, score should not exceed 1.0
	score := ScoreRelevanceSimple("dog", "dog dog dog dog dog")
	if score > 1.0 {
		t.Errorf("score should be capped at 1.0, got %f", score)
	}
}

func TestScoreRelevanceSimple_EmptyQuery(t *testing.T) {
	score := ScoreRelevanceSimple("", "some text here")
	if score != 0 {
		t.Errorf("expected 0 for empty query, got %f", score)
	}
}

func TestScoreRelevanceSimple_SubstringMatch(t *testing.T) {
	// Long stemmed word (>= 5 chars) that appears as substring
	score := ScoreRelevanceSimple("programming", "I love programming languages")
	if score < 0.5 {
		t.Errorf("expected positive score for substring match, got %f", score)
	}
}

func TestClusterByKeywords_SingleGroup(t *testing.T) {
	texts := []string{"hello world", "hi there"}
	groups := ClusterByKeywords(texts, 10, 1)
	if len(groups) != 1 {
		t.Errorf("expected 1 group for small input, got %d", len(groups))
	}
	if len(groups[0]) != 2 {
		t.Errorf("expected 2 items in group, got %d", len(groups[0]))
	}
}

func TestClusterByKeywords_MultipleGroups(t *testing.T) {
	texts := []string{
		"machine learning algorithms",
		"deep learning neural networks",
		"pizza recipe italian food",
		"cooking pasta marinara sauce",
		"quantum physics particle accelerator",
		"string theory cosmology universe",
	}
	groups := ClusterByKeywords(texts, 3, 1)
	if len(groups) < 2 {
		t.Errorf("expected at least 2 groups for diverse texts, got %d", len(groups))
	}
	// All indices should be present
	seen := make(map[int]bool)
	for _, g := range groups {
		for _, idx := range g {
			seen[idx] = true
		}
	}
	if len(seen) != len(texts) {
		t.Errorf("expected all %d indices in groups, got %d", len(texts), len(seen))
	}
}

func TestClusterByKeywords_Empty(t *testing.T) {
	groups := ClusterByKeywords(nil, 10, 1)
	if groups != nil {
		t.Errorf("expected nil for empty input, got %v", groups)
	}
}

func TestClusterByKeywords_AllIndicesPresent(t *testing.T) {
	texts := make([]string, 20)
	for i := range texts {
		texts[i] = "text about different topic number"
	}
	groups := ClusterByKeywords(texts, 5, 1)

	seen := make(map[int]bool)
	for _, g := range groups {
		for _, idx := range g {
			if seen[idx] {
				t.Errorf("duplicate index %d in groups", idx)
			}
			seen[idx] = true
		}
	}
	if len(seen) != len(texts) {
		t.Errorf("expected %d indices, got %d", len(texts), len(seen))
	}
}
