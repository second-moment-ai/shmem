package sharing

import "testing"

// A title logged with a target names shares of its facts to that target
// only; one logged without (a backfilled unaimed nomination) names a
// share of its facts anywhere, after any target-specific title.
func TestNominationTitlesOf(t *testing.T) {
	titles := nominationTitles{
		{"team", "f1"}:  "Aimed",
		{"", "f2"}:      "Unaimed",
		{"other", "f2"}: "Aimed elsewhere",
	}
	for _, tc := range []struct {
		target string
		ids    []string
		want   string
	}{
		{"team", []string{"f1"}, "Aimed"},
		{"other", []string{"f1"}, ""},
		{"team", []string{"x", "f2"}, "Unaimed"},
		{"other", []string{"f2"}, "Aimed elsewhere"},
		{"team", []string{"x"}, ""},
	} {
		if got := titles.of(tc.target, tc.ids); got != tc.want {
			t.Errorf("of(%q, %v) = %q, want %q", tc.target, tc.ids, got, tc.want)
		}
	}
}
