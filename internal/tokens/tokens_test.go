package tokens

import (
	"math"
	"testing"
)

func TestNewTokenStats_Empty(t *testing.T) {
	stats := NewTokenStats(nil)
	if stats.Count != 0 || stats.Total != 0 || stats.Min != 0 || stats.Max != 0 || stats.Mean != 0.0 {
		t.Errorf("expected zero stats for nil input, got %+v", stats)
	}
}

func TestNewTokenStats_SingleItem(t *testing.T) {
	stats := NewTokenStats([]string{"hello world"})
	if stats.Count != 1 {
		t.Errorf("Count = %d, want 1", stats.Count)
	}
	if stats.Total <= 0 {
		t.Errorf("Total should be > 0, got %d", stats.Total)
	}
	if stats.Min != stats.Max {
		t.Errorf("Min (%d) != Max (%d) for single item", stats.Min, stats.Max)
	}
	if stats.Mean != float64(stats.Total) {
		t.Errorf("Mean (%f) != Total (%d) for single item", stats.Mean, stats.Total)
	}
}

func TestNewTokenStats_MultipleItems(t *testing.T) {
	texts := []string{
		"short",
		"this is a medium length string for testing",
		"x",
	}
	stats := NewTokenStats(texts)

	if stats.Count != 3 {
		t.Errorf("Count = %d, want 3", stats.Count)
	}
	if stats.Min > stats.Max {
		t.Errorf("Min (%d) > Max (%d)", stats.Min, stats.Max)
	}
	if stats.Total <= 0 {
		t.Error("Total should be > 0")
	}
	expectedMean := float64(stats.Total) / float64(stats.Count)
	if math.Abs(stats.Mean-expectedMean) > 0.001 {
		t.Errorf("Mean = %f, expected %f", stats.Mean, expectedMean)
	}
}

func TestPackByBudget_Empty(t *testing.T) {
	items, used := PackByBudget[string](
		nil, 100,
		func(s string) int { return len(s) },
		func(s string) float64 { return 1.0 },
		"greedy",
	)
	if items != nil {
		t.Errorf("expected nil for empty input, got %v", items)
	}
	if used != 0 {
		t.Errorf("expected 0 used, got %d", used)
	}
}

func TestPackByBudget_ZeroBudget(t *testing.T) {
	items, used := PackByBudget[string](
		[]string{"hello"},
		0,
		func(s string) int { return len(s) },
		func(s string) float64 { return 1.0 },
		"greedy",
	)
	if items != nil {
		t.Errorf("expected nil for zero budget, got %v", items)
	}
	if used != 0 {
		t.Errorf("expected 0 used, got %d", used)
	}
}

func TestPackByBudget_Greedy(t *testing.T) {
	type item struct {
		name   string
		tokens int
		score  float64
	}
	items := []item{
		{"big-low", 100, 1.0},    // ratio: 0.01
		{"small-high", 10, 5.0},  // ratio: 0.5
		{"medium-med", 50, 10.0}, // ratio: 0.2
	}

	selected, used := PackByBudget(
		items,
		60,
		func(it item) int { return it.tokens },
		func(it item) float64 { return it.score },
		"greedy",
	)

	// Greedy should pick by best score/token ratio
	// small-high (ratio 0.5, tokens 10) first
	// medium-med (ratio 0.2, tokens 50) second -> 10+50=60, fits
	// big-low (ratio 0.01, tokens 100) -> 60+100=160, doesn't fit
	if len(selected) != 2 {
		t.Fatalf("expected 2 selected, got %d", len(selected))
	}
	if used != 60 {
		t.Errorf("expected 60 tokens used, got %d", used)
	}
}

func TestPackByBudget_TopN(t *testing.T) {
	type item struct {
		name   string
		tokens int
		score  float64
	}
	items := []item{
		{"low-small", 10, 1.0},
		{"high-big", 100, 10.0},
		{"med-med", 50, 5.0},
	}

	selected, used := PackByBudget(
		items,
		60,
		func(it item) int { return it.tokens },
		func(it item) float64 { return it.score },
		"topn",
	)

	// TopN picks by score only:
	// high-big (score 10, tokens 100) -> 100 > 60, doesn't fit
	// med-med (score 5, tokens 50) -> 50 <= 60, fits
	// low-small (score 1, tokens 10) -> 50+10=60, fits
	if len(selected) != 2 {
		t.Fatalf("expected 2 selected, got %d", len(selected))
	}
	if used != 60 {
		t.Errorf("expected 60 tokens used, got %d", used)
	}
}

func TestPackByBudget_AllFit(t *testing.T) {
	items := []string{"a", "bb", "ccc"}
	selected, used := PackByBudget(
		items,
		1000,
		func(s string) int { return len(s) },
		func(s string) float64 { return float64(len(s)) },
		"greedy",
	)
	if len(selected) != 3 {
		t.Errorf("expected all 3 items, got %d", len(selected))
	}
	if used != 6 { // 1+2+3
		t.Errorf("expected 6 used, got %d", used)
	}
}

func TestPackByBudget_NoneFit(t *testing.T) {
	items := []string{"this is too long"}
	selected, used := PackByBudget(
		items,
		5,
		func(s string) int { return len(s) },
		func(s string) float64 { return 1.0 },
		"greedy",
	)
	if len(selected) != 0 {
		t.Errorf("expected 0 selected, got %d", len(selected))
	}
	if used != 0 {
		t.Errorf("expected 0 used, got %d", used)
	}
}
