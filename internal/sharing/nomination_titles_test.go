package sharing

import "testing"

// A share event takes a nomination's title only from an entry that
// placed exactly its facts, in any order: a later share of some of them
// by id keeps its first-line title. An entry for the event's target
// wins over one logged with no target (a backfilled unaimed
// nomination), which matches any target.
func TestNominationTitlesOf(t *testing.T) {
	titles := nominationTitles{
		"a": {{target: "team", ids: []string{"a", "b", "c"}, title: "Span"}},
		"d": {
			{target: "", ids: []string{"d"}, title: "Unaimed"},
			{target: "other", ids: []string{"d"}, title: "Aimed elsewhere"},
		},
	}
	for _, tc := range []struct {
		target string
		ids    []string
		want   string
	}{
		{"team", []string{"c", "a", "b"}, "Span"},
		{"team", []string{"a"}, ""},
		{"team", []string{"a", "b", "c", "x"}, ""},
		{"elsewhere", []string{"a", "b", "c"}, ""},
		{"team", []string{"d"}, "Unaimed"},
		{"other", []string{"d"}, "Aimed elsewhere"},
		{"team", nil, ""},
	} {
		if got := titles.of(tc.target, tc.ids); got != tc.want {
			t.Errorf("of(%q, %v) = %q, want %q", tc.target, tc.ids, got, tc.want)
		}
	}
}
