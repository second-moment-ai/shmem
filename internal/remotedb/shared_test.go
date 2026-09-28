package remotedb

import (
	"slices"
	"testing"
)

func TestParseSharedProjects(t *testing.T) {
	for _, tc := range []struct {
		name    string
		text    string
		want    []string
		wantErr bool
	}{
		{"listing", "Projects shared with you:\n  alice/team (group=alice/team, perms=r)\n  bob/wiki (group=bob/eng, perms=rw)", []string{"alice/team", "bob/wiki"}, false},
		{"no groups", "No shared projects (not a member of any groups).", nil, false},
		{"no projects", "No projects shared with you.", nil, false},
		// Unparseable output must not read as "every space revoked":
		// the sweep would drop every shared copy.
		{"reworded", "Shared with you: alice/team [r]", nil, true},
		{"empty", "", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSharedProjects(tc.text)
			if (err != nil) != tc.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tc.wantErr)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
