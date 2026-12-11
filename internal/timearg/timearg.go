// Package timearg parses the time arguments every shmem tool and command
// takes (since, before, now), so that a format one accepts works on all
// of them and a value none of them can read is an error, never a silent
// default.
package timearg

import (
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Formats is the shared wording for schemas and help text.
const Formats = "an RFC3339 time, a date (YYYY-MM-DD or YYYY/MM/DD, optionally with HH:MM or HH:MM:SS), " +
	"or a window back from now (30m, 48h, 7d, 2w)"

// ZoneNote says how a time without an offset is read: in the zone of the
// machine running shmem, which for a local install is the caller's own.
// The hosted server cannot know the caller's zone and reads it as UTC.
const ZoneNote = "A date or time without an offset is read in the local time zone of the machine running shmem " +
	"(UTC on the hosted server); give an RFC3339 offset when the zone matters."

// absoluteLayouts are tried in order after RFC3339.
var absoluteLayouts = []string{
	"2006-01-02T15:04:05", "2006-01-02T15:04", "2006-01-02 15:04:05", "2006-01-02 15:04", "2006-01-02",
	"2006/01/02T15:04:05", "2006/01/02T15:04", "2006/01/02 15:04:05", "2006/01/02 15:04", "2006/01/02",
}

var windowRe = regexp.MustCompile(`^(\d+)\s*(m|min|mins|minutes?|h|hrs?|hours?|d|days?|w|weeks?)$`)

// Parse reads s as an absolute time or a window back from now. A date
// or time without an offset is read in loc. An empty s is an error:
// callers treat an absent argument themselves.
func Parse(s string, now time.Time, loc *time.Location) (time.Time, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return time.Time{}, fmt.Errorf("empty time: want %s", Formats)
	}
	if t, ok := Absolute(v, loc); ok {
		return t, nil
	}
	if d, ok := window(v); ok {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("cannot read time %q: want %s", s, Formats)
}

// Absolute reads s as an RFC3339 time or a date, with or without a time
// of day; one without an offset is read in loc. ok is false for anything
// else, including a window back from now.
func Absolute(s string, loc *time.Location) (_ time.Time, ok bool) {
	v := strings.TrimSpace(s)
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t, true
	}
	for _, layout := range absoluteLayouts {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// window reads a non-negative Go duration ("90m", "1h30m") or a count of
// minutes, hours, days or weeks ("7d", "2 weeks").
func window(s string) (time.Duration, bool) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, d >= 0
	}
	m := windowRe.FindStringSubmatch(strings.ToLower(s))
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0, false
	}
	unit := map[byte]time.Duration{'m': time.Minute, 'h': time.Hour, 'd': 24 * time.Hour, 'w': 7 * 24 * time.Hour}[m[2][0]]
	if int64(n) > int64(math.MaxInt64/unit) {
		return 0, false
	}
	return time.Duration(n) * unit, true
}
