// Package timearg parses the time arguments every shmem tool and command
// takes (since, before, now), so that a format one accepts works on all
// of them and a value none of them can read is an error, never a silent
// default.
package timearg

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Formats is the shared wording for schemas and help text.
const Formats = "a date (YYYY-MM-DD or YYYY/MM/DD), optionally with a time (HH:MM or HH:MM:SS) " +
	"and a time zone (Z or -08:00); or a window back from now (30m, 48h, 7d, 2w)"

// ZoneNote is the wording for agents, on the MCP tools: their times are
// UTC. A server cannot know its caller's zone, so a time without one is
// UTC and agents convert.
const ZoneNote = "Times are UTC: a date or time without an offset is read as UTC, " +
	"so convert a local time to UTC first (or give an RFC3339 offset)."

// NowNote is the wording for ask_memory's now, the one agent time that
// is not UTC: the answer's "today" is now's date in now's own offset, and
// a UTC time would give the date in UTC, not the user's.
const NowNote = "Give your local time with its offset (2026-12-01T20:00:00-08:00): " +
	"the answer's \"today\" is the date in that offset, and a time without an offset is read as UTC."

// LocalNote is the wording for people, on the CLI: their times are in
// the machine's zone, so no one converts in a terminal.
const LocalNote = "Times are in your local time zone. To give a UTC time, add Z at the end: 2026-12-01 09:00Z"

// ErrBadTime is wrapped by every error Parse returns, so a caller can
// tell a bad time argument from other failures.
var ErrBadTime = errors.New("cannot read time")

// timeLayouts are a date and a time of day, in every spelling Formats
// allows: either date separator, T or a space, with or without seconds.
// zonedLayouts are the same with a trailing zone (Z or -08:00), so a
// zone can follow any time Formats lists, not just RFC3339's. A bare
// date takes no zone: a date is a whole day, wherever it is.
var timeLayouts, zonedLayouts = func() (plain, zoned []string) {
	for _, date := range []string{"2006-01-02", "2006/01/02"} {
		for _, sep := range []string{"T", " "} {
			for _, clock := range []string{"15:04:05", "15:04"} {
				plain = append(plain, date+sep+clock)
				zoned = append(zoned, date+sep+clock+"Z07:00")
			}
		}
	}
	return plain, zoned
}()

var windowRe = regexp.MustCompile(`^(\d+)\s*(m|min|mins|minutes?|h|hrs?|hours?|d|days?|w|weeks?)$`)

// Parse reads s as an absolute time or a window back from now. A date
// or time without an offset is in loc: UTC for agents, the machine's
// zone for people. An empty s is an error: callers treat an absent
// argument themselves.
func Parse(s string, now time.Time, loc *time.Location) (time.Time, error) {
	v := strings.TrimSpace(s)
	if v == "" {
		return time.Time{}, fmt.Errorf("%w: it is empty; want %s", ErrBadTime, Formats)
	}
	if t, ok := absolute(v, loc); ok {
		return t, nil
	}
	if d, ok := window(v); ok {
		return now.Add(-d), nil
	}
	return time.Time{}, fmt.Errorf("%w %q: want %s", ErrBadTime, s, Formats)
}

// absolute reads s as an RFC3339 time, or a date with or without a time
// of day and a zone (in loc without one). ok is false for anything else.
func absolute(v string, loc *time.Location) (_ time.Time, ok bool) {
	if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
		return t, true
	}
	for _, layout := range zonedLayouts {
		if t, err := time.Parse(layout, v); err == nil {
			return t, true
		}
	}
	for _, layout := range append(timeLayouts, "2006-01-02", "2006/01/02") {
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
