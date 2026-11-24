package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestScrubPaths(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"[Read] /Users/alice/src/app/main.go", "[Read] ~/src/app/main.go"},
		{"cd /home/bob/repos/app && make", "cd ~/repos/app && make"},
		{`dir C:\Users\carol\work`, `dir ~\work`},
		{"wrote /private/tmp/claude-501/-Users-alice-repos-acme-api/562977c4-8443-42e1-87a6-0070e206f1dd/scratchpad/c126.md",
			"wrote <tmp>/scratchpad/c126.md"},
		{"log in /var/folders/_f/xtk7809s4b7frw8m7p2xv9tw0000gn/T/run.log", "log in <tmp>/run.log"},
		{"~/.claude/projects/-Users-alice-repos-app/notes.md", "~/.claude/projects/-~-repos-app/notes.md"},
		{"the shared folder /Users/Shared/demo stays", "the shared folder /Users/Shared/demo stays"},
		{"home is /Users/alice", "home is ~"},
		{"no paths here: users/teams and /usr/local/bin", "no paths here: users/teams and /usr/local/bin"},
	} {
		if got := ScrubPaths(tc.in); got != tc.want {
			t.Errorf("ScrubPaths(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShipContentScrubsPathsOnlyWhenAsked(t *testing.T) {
	f := types.Fact{Source: types.SourceLLM, Content: "Saved it to /Users/alice/notes/plan.md."}
	if got := (Publisher{}).ShipContent(f); got != f.Content {
		t.Errorf("a share by id ships as written, got %q", got)
	}
	if got := (Publisher{ScrubPaths: true}).ShipContent(f); got != "Saved it to ~/notes/plan.md." {
		t.Errorf("a nominated span ships scrubbed, got %q", got)
	}
}
