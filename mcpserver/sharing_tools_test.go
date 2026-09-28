package mcpserver

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestParseRelativeDays(t *testing.T) {
	cases := map[string]time.Duration{
		"1d": 24 * time.Hour,
		"3d": 72 * time.Hour,
		"2w": 14 * 24 * time.Hour,
	}
	for in, want := range cases {
		got, err := parseRelativeDays(in)
		if err != nil || got != want {
			t.Errorf("parseRelativeDays(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "d", "xd", "5x"} {
		if _, err := parseRelativeDays(bad); err == nil {
			t.Errorf("parseRelativeDays(%q) must error", bad)
		}
	}
}

func TestWindowContent(t *testing.T) {
	s := "abcdefghij" // 10 runes

	w, total, more, next := windowContent(s, 0, 4)
	if w != "abcd" || total != 10 || !more || next != 4 {
		t.Fatalf("page 1: %q total=%d more=%v next=%d", w, total, more, next)
	}
	w, _, more, next = windowContent(s, 4, 4)
	if w != "efgh" || !more || next != 8 {
		t.Fatalf("page 2: %q more=%v next=%d", w, more, next)
	}
	w, _, more, _ = windowContent(s, 8, 4)
	if w != "ij" || more {
		t.Fatalf("last page: %q more=%v (want no more)", w, more)
	}
	// Default limit fits the whole body in one window.
	if _, _, more, _ = windowContent(s, 0, 0); more {
		t.Error("default limit should fit 10 chars with no more")
	}
	// Offset past the end yields an empty window, not a panic.
	if w, _, more, _ = windowContent(s, 99, 4); w != "" || more {
		t.Errorf("offset past end: %q more=%v", w, more)
	}
	// A huge limit must clamp, not overflow the slice bounds (would panic
	// and, with no recover on tool handlers, crash shmem-mcp).
	if w, _, more, _ = windowContent(s, 5, math.MaxInt); w != "fghij" || more {
		t.Errorf("huge limit: %q more=%v", w, more)
	}
	// Windows split on rune, not byte, boundaries.
	if w, _, _, next = windowContent("héllo", 0, 2); w != "hé" || next != 2 {
		t.Errorf("multibyte window: %q next=%d", w, next)
	}
}

func TestNominationBody(t *testing.T) {
	// One fact renders as its bare content (distilled case).
	if got := nominationBody([]types.Fact{{ID: "a", Content: "solo body"}}); got != "solo body" {
		t.Errorf("single-fact body = %q", got)
	}
	// A span headers each member so the reviewer can tell them apart.
	got := nominationBody([]types.Fact{
		{ID: "a", Content: "one"}, {ID: "b", Content: "two"},
	})
	if !strings.Contains(got, "fact 1/2 (a)") || !strings.Contains(got, "fact 2/2 (b)") ||
		!strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Errorf("span body missing headers/content: %q", got)
	}
}
