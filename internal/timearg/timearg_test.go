package timearg

import (
	"strings"
	"testing"
	"time"
)

func TestParse(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Time
	}{
		// RFC3339 keeps its own offset.
		{"2026-12-01T08:00:00Z", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)},
		{"2026-12-01T08:00:00.5-05:00", time.Date(2026, 12, 1, 13, 0, 0, 5e8, time.UTC)},
		// A date or time without an offset is UTC.
		{"2026-12-01", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		{"2026/12/01", time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)},
		// Date with a time of day.
		{"2026-12-01 09:30", time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)},
		{"2026-12-01T09:30:15", time.Date(2026, 12, 1, 9, 30, 15, 0, time.UTC)},
		{"2026/12/01 09:30", time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)},
		{"2026/12/01 09:30:15", time.Date(2026, 12, 1, 9, 30, 15, 0, time.UTC)},
		// A zone after any date and time, not only RFC3339's.
		{"2026-12-01 09:30Z", time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)},
		{"2026-12-01T09:30Z", time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)},
		{"2026-12-01 09:30:15Z", time.Date(2026, 12, 1, 9, 30, 15, 0, time.UTC)},
		{"2026/12/01 09:30Z", time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)},
		{"2026/12/01T20:00-08:00", time.Date(2026, 12, 2, 4, 0, 0, 0, time.UTC)},
		{"2026-12-01 20:00:00+05:30", time.Date(2026, 12, 1, 14, 30, 0, 0, time.UTC)},
		// Windows back from now.
		{"30m", now.Add(-30 * time.Minute)},
		{"48h", now.Add(-48 * time.Hour)},
		{"1h30m", now.Add(-90 * time.Minute)},
		{"7d", now.Add(-7 * 24 * time.Hour)},
		{"2w", now.Add(-14 * 24 * time.Hour)},
		{"2 weeks", now.Add(-14 * 24 * time.Hour)},
		{" 3D ", now.Add(-3 * 24 * time.Hour)},
	}
	for _, c := range cases {
		got, err := Parse(c.in, now, time.UTC)
		if err != nil {
			t.Errorf("Parse(%q): %v", c.in, err)
			continue
		}
		if !got.Equal(c.want) {
			t.Errorf("Parse(%q) = %v, want %v", c.in, got, c.want)
		}
	}
}

func TestParseRejects(t *testing.T) {
	now := time.Now()
	for _, in := range []string{"", "  ", "yesterday", "-1h", "7x", "2026-13-01", "2026/12/01Z", "2026-12-01Z", "2026-12-01 09:30 Z", "2026-12-01 09:30-0800", "12/01/2026", "99999999999999999w"} {
		if got, err := Parse(in, now, time.UTC); err == nil {
			t.Errorf("Parse(%q) = %v, want an error", in, got)
		} else if in != "" && strings.TrimSpace(in) != "" && !strings.Contains(err.Error(), Formats) {
			t.Errorf("Parse(%q) error %q does not name the formats", in, err)
		}
	}
}

// A date or time without an offset is in the zone given; one with an
// offset, and a window, are not.
func TestParseLocation(t *testing.T) {
	tokyo := time.FixedZone("UTC+9", 9*3600)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2026-12-01", time.Date(2026, 11, 30, 15, 0, 0, 0, time.UTC)},
		{"2026/12/01 09:30", time.Date(2026, 12, 1, 0, 30, 0, 0, time.UTC)},
		{"2026-12-01T09:00:00Z", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)},
		{"2026-12-01 09:00Z", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)},
		{"7d", now.Add(-7 * 24 * time.Hour)},
	}
	for _, c := range cases {
		got, err := Parse(c.in, now, tokyo)
		if err != nil || !got.Equal(c.want) {
			t.Errorf("Parse(%q, UTC+9) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
}
