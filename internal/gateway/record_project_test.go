package gateway

import "testing"

// A project carried in a record's attributes is used only when it is a
// project tag; a path is ignored.
func TestRecordProjectIgnoresPaths(t *testing.T) {
	for v, want := range map[string]string{
		"team":       "team",
		"../../etc":  "",
		"alice/team": "",
		"..":         "",
	} {
		r := Record{Attrs: map[string]string{DefaultProjectKeys[0]: v}}
		if got := r.project(Options{}); got != want {
			t.Errorf("project(%q) = %q, want %q", v, got, want)
		}
	}
}
