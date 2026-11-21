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
