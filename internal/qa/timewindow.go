package qa

import (
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TimeWindow is the time range a question's wording points at, and how Ask
// used it. Ask reports it in Result so callers can tell the user: a window
// that narrows retrieval without saying so is how an answer goes wrong with
// no sign anything happened.
type TimeWindow struct {
	// Phrase is the text in the question that set the window.
	Phrase string
	// Since and Before bound the window; a zero value is unbounded.
	Since, Before time.Time
	// Exact marks a window the asker stated precisely ("in the last 3
	// hours"). An exact window filters retrieval. Any other phrase ("last
	// week", "recently") only makes sure facts from the window are among
	// those consulted; facts outside it still compete on relevance.
	Exact bool
	// Widened is set when an exact window held no facts and Ask searched
	// all of memory instead.
	Widened bool
}

// Describe renders the window for a one-line notice to the user.
func (w TimeWindow) Describe() string {
	span := describeSpan(w.Since, w.Before)
	switch {
	case w.Widened:
		return fmt.Sprintf("%q: nothing in memory from %s, so searched all of it", w.Phrase, span)
	case w.Exact:
		return fmt.Sprintf("%q: only facts from %s", w.Phrase, span)
	default:
		return fmt.Sprintf("%q: favored facts from %s; older and newer facts still considered", w.Phrase, span)
	}
}

func describeSpan(since, before time.Time) string {
	const layout = "Mon Jan 2 15:04"
	switch {
	case before.IsZero():
		return "since " + since.Format(layout)
	case since.IsZero():
		return "before " + before.Format(layout)
	default:
		return since.Format(layout) + " to " + before.Format(layout)
	}
}

// relTimePatterns maps time phrases to windows, first match wins, so more
// specific phrases come before the ones they contain ("in the last week"
// before "last week").
//
// Calendar phrases use the calendar in now's location: "last week" is the
// previous Monday-to-Sunday week, not the 7 days that ended 7 days ago.
// Asked on a Monday, the rolling reading covers almost none of the week the
// asker means.
var relTimePatterns = []struct {
	re     *regexp.Regexp
	exact  bool
	window func(m []string, now time.Time) (since, before time.Time)
}{
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) (\d+)\s*minutes?\b`), true, func(m []string, now time.Time) (time.Time, time.Time) {
		return now.Add(-time.Duration(atoi(m[1])) * time.Minute), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) (\d+)\s*hours?\b`), true, func(m []string, now time.Time) (time.Time, time.Time) {
		return now.Add(-time.Duration(atoi(m[1])) * time.Hour), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) (\d+)\s*days?\b`), true, func(m []string, now time.Time) (time.Time, time.Time) {
		return now.AddDate(0, 0, -atoi(m[1])), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) (\d+)\s*weeks?\b`), true, func(m []string, now time.Time) (time.Time, time.Time) {
		return now.AddDate(0, 0, -7*atoi(m[1])), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\b(?:in the )?(?:last|past) hour\b`), true, func(_ []string, now time.Time) (time.Time, time.Time) {
		return now.Add(-time.Hour), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\b(\d+)\s*minutes? ago\b`), true, func(m []string, now time.Time) (time.Time, time.Time) {
		n := atoi(m[1])
		return now.Add(-time.Duration(n+5) * time.Minute), now.Add(-time.Duration(max(n-5, 0)) * time.Minute)
	}},
	{regexp.MustCompile(`(?i)\btoday\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return startOfDay(now), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\byesterday\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		today := startOfDay(now)
		return today.AddDate(0, 0, -1), today
	}},
	{regexp.MustCompile(`(?i)\b(?:(?:in|over|during) the (?:last|past)|the past) week\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return now.AddDate(0, 0, -7), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\bthis week\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return startOfWeek(now), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\blast week\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		monday := startOfWeek(now)
		return monday.AddDate(0, 0, -7), monday
	}},
	{regexp.MustCompile(`(?i)\b(?:(?:in|over|during) the (?:last|past)|the past) month\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return now.AddDate(0, -1, 0), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\bthis month\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		y, mo, _ := now.Date()
		return time.Date(y, mo, 1, 0, 0, 0, 0, now.Location()), time.Time{}
	}},
	{regexp.MustCompile(`(?i)\blast month\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		y, mo, _ := now.Date()
		first := time.Date(y, mo, 1, 0, 0, 0, 0, now.Location())
		return first.AddDate(0, -1, 0), first
	}},
	{regexp.MustCompile(`(?i)\bjust now\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return now.Add(-time.Hour), time.Time{}
	}},
	// "Recently" covers days to weeks in how people ask about their work;
	// it used to mean the last hour, which excluded nearly everything. A
	// bare "just" is not a time phrase at all ("I just want to know …").
	{regexp.MustCompile(`(?i)\b(?:recently|lately)\b`), false, func(_ []string, now time.Time) (time.Time, time.Time) {
		return now.AddDate(0, 0, -14), time.Time{}
	}},
}

func atoi(s string) int {
	n, _ := strconv.Atoi(s)
	return n
}

func startOfDay(t time.Time) time.Time {
	y, m, d := t.Date()
	return time.Date(y, m, d, 0, 0, 0, 0, t.Location())
}

// startOfWeek returns midnight on the Monday of t's week.
func startOfWeek(t time.Time) time.Time {
	daysSinceMonday := (int(t.Weekday()) + 6) % 7
	return startOfDay(t).AddDate(0, 0, -daysSinceMonday)
}

// extractTimeWindow finds the first time phrase in question and returns the
// window it points at, relative to now.
func extractTimeWindow(question string, now time.Time) (TimeWindow, bool) {
	for _, p := range relTimePatterns {
		if m := p.re.FindStringSubmatch(question); m != nil {
			since, before := p.window(m, now)
			return TimeWindow{Phrase: m[0], Since: since, Before: before, Exact: p.exact}, true
		}
	}
	return TimeWindow{}, false
}

// mergeWindowFirst combines recall from inside a soft time window with
// recall over all of memory, up to n facts: the best in-window facts take
// up to half the budget, the best facts overall fill the rest, and any room
// left goes to further in-window facts. Neither list can crowd the other
// out, so a phrase that names the wrong window costs some of the budget
// rather than the answer.
func mergeWindowFirst(inWindow, overall []types.Fact, n int) []types.Fact {
	out := make([]types.Fact, 0, n)
	seen := make(map[types.FactID]bool, n)
	add := func(f types.Fact) {
		if len(out) < n && !seen[f.ID] {
			seen[f.ID] = true
			out = append(out, f)
		}
	}
	half := (n + 1) / 2
	for i := 0; i < len(inWindow) && len(out) < half; i++ {
		add(inWindow[i])
	}
	for _, f := range overall {
		add(f)
	}
	for _, f := range inWindow {
		add(f)
	}
	return out
}
