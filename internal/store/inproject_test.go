package store

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// InProject is the one rule every project-scoped read uses: a loaded
// member set decides, so a fact shared in from another project counts.
func TestInProject(t *testing.T) {
	shared := types.Fact{ID: "s", Project: "notes"} // primary notes, also in team
	own := types.Fact{ID: "o", Project: "team"}
	loose := types.Fact{ID: "l", Project: ""}
	members := map[types.FactID]bool{"s": true, "o": true}
	for _, c := range []struct {
		name    string
		f       types.Fact
		project string
		members map[types.FactID]bool
		want    bool
	}{
		{"shared in, members loaded", shared, "team", members, true},
		{"shared in, no members: primary only", shared, "team", nil, false},
		{"written there", own, "team", members, true},
		{"written there, no members", own, "team", nil, true},
		{"elsewhere", loose, "team", members, false},
		{"default holds no-project facts", loose, "default", nil, true},
		{"default never takes a project's fact", own, "default", members, false},
	} {
		if got := InProject(c.f, c.project, c.members); got != c.want {
			t.Errorf("%s: InProject = %v, want %v", c.name, got, c.want)
		}
	}
}
