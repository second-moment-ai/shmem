package cli

import "testing"

func TestTruncateTitle(t *testing.T) {
	for _, c := range []struct {
		in   string
		max  int
		want string
	}{
		{"Short title", 40, "Short title"},
		{"Flaky webhook retry tests (time.Sleep in handler) bypassing fake clock", 44, "Flaky webhook retry tests…"},
		{"Release checklist now includes the docs deploy step", 30, "Release checklist now…"},
		{"Supercalifragilisticexpialidociousness", 12, "Supercalifr…"},
	} {
		if got := truncateTitle(c.in, c.max); got != c.want {
			t.Errorf("truncateTitle(%q, %d) = %q, want %q", c.in, c.max, got, c.want)
		}
		if n := len([]rune(truncateTitle(c.in, c.max))); n > c.max {
			t.Errorf("truncateTitle(%q, %d) is %d runes", c.in, c.max, n)
		}
	}
}

func TestShareResultHead(t *testing.T) {
	one := shareResult{FactIDs: []string{"f1"}, Snippet: "Deploy notes", Target: "team"}
	if got, want := shareResultHead(one), "Shared 1 fact → team\n  \"Deploy notes\" (f1)\n"; got != want {
		t.Errorf("one fact: %q, want %q", got, want)
	}
	two := shareResult{FactIDs: []string{"f1", "f2"}, Snippet: "Deploy notes", Target: "team"}
	if got, want := shareResultHead(two), "Shared 2 facts as one span → team\n  \"Deploy notes\" (f1, and 1 more)\n"; got != want {
		t.Errorf("two facts: %q, want %q", got, want)
	}
}
