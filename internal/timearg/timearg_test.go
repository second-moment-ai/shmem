package timearg

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	la, err := time.LoadLocation("America/Los_Angeles")
	if err != nil {
		t.Skip("no tzdata:", err)
	}
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		loc  *time.Location
		want time.Time
	}{
		// RFC3339 keeps its own offset whatever the zone.
		{"2026-12-01T08:00:00Z", la, time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)},
		{"2026-12-01T08:00:00.5-05:00", la, time.Date(2026, 12, 1, 13, 0, 0, 5e8, time.UTC)},
		// A bare date is midnight in the given zone.
		{"2026-12-01", la, time.Date(2026, 12, 1, 0, 0, 0, 0, la)},
		{"2026/12/01", la, time.Date(2026, 12, 1, 0, 0, 0, 0, la)},
		{"2026-12-01", time.UTC, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{"2026/12/01", time.UTC, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		// Date with a time of day.
		{"2026-12-01 09:30", la, time.Date(2026, 12, 1, 9, 30, 0, 0, la)},
		{"2026-12-01T09:30:15", la, time.Date(2026, 12, 1, 9, 30, 15, 0, la)},
		{"2026/12/01 09:30", la, time.Date(2026, 12, 1, 9, 30, 0, 0, la)},
		{"2026/12/01 09:30:15", la, time.Date(2026, 12, 1, 9, 30, 15, 0, la)},
		// Windows back from now.
		{"30m", la, now.Add(-30 * time.Minute)},
		{"48h", la, now.Add(-48 * time.Hour)},
		{"1h30m", la, now.Add(-90 * time.Minute)},
		{"7d", la, now.Add(-7 * 24 * time.Hour)},
		{"2w", la, now.Add(-14 * 24 * time.Hour)},
		{"2 weeks", la, now.Add(-14 * 24 * time.Hour)},
		{" 3D ", la, now.Add(-3 * 24 * time.Hour)},
	}
	for _, c := range cases {
		got, err := Parse(c.in, now, c.loc)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("Parse(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestAbsolute(t *testing.T) {
	if got, ok := Absolute("2026-12-01", time.UTC); !ok || !got.Equal(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)) {
		t.Errorf("Absolute(2026-12-01) = %v, %v", got, ok)
	}
	for _, in := range []string{"7d", "48h", "all", ""} {
		if _, ok := Absolute(in, time.UTC); ok {
			t.Errorf("Absolute(%q) is ok; want only absolute times", in)
		}
	}
}

func TestParseRejects(t *testing.T) {
	now := time.Now()
	for _, in := range []string{"", "  ", "yesterday", "-1h", "7x", "2026-13-01", "2026/12/01Z", "12/01/2026", "99999999999999999w"} {
		if got, err := Parse(in, now, time.UTC); err == nil {
			t.Errorf("Parse(%q) = %v, want an error", in, got)
		} else if in != "" && strings.TrimSpace(in) != "" && !strings.Contains(err.Error(), Formats) {
			t.Errorf("Parse(%q) error %q does not name the formats", in, err)
		}
	}
}
