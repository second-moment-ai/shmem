package sharing

import (
	"strings"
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
		// Not paths: a URL, an API route, a hyphenated word.
		{"see https://example.com/home/about", "see https://example.com/home/about"},
		{"GET /api/Users/42 returned 404", "GET /api/Users/42 returned 404"},
		{"the nav-home-link-active class", "the nav-home-link-active class"},
		// More spellings of a home directory.
		{`"cwd":"C:\\Users\\carol\\work"`, `"cwd":"~\\work"`},
		{"opened C:/Users/carol/work", "opened ~/work"},
		{"as root in /root/.config", "as root in ~/.config"},
		{"~/.claude/projects/-Users-alice/session.jsonl", "~/.claude/projects/-~/session.jsonl"},
		{"(/Users/alice/x)", "(~/x)"},
		// An agent's temp directory outside a session's scratch.
		{"cloned into /tmp/claude-501/app-checkout and built", "cloned into <tmp>/app-checkout and built"},
		{"cat /private/tmp/claude-501/out.log", "cat <tmp>/out.log"},
		{"ls /tmp/claude-501", "ls <tmp>"},
		// Paths one separator apart.
		{"PATH=/tmp/claude-501:/tmp/claude-501/bin", "PATH=<tmp>:<tmp>/bin"},
		{"ls /tmp/claude-501 /tmp/claude-501/out.log", "ls <tmp> <tmp>/out.log"},
		{"PATH=/home/alice:/home/alice/bin:/root", "PATH=~:~/bin:~"},
		{"kept: /tmp/claude-notes/x and /tmp/other", "kept: /tmp/claude-notes/x and /tmp/other"},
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

// A .shmemignore rule written against a home path still fires on a
// nominated span: the filters read the text before paths are scrubbed.
func TestShareFiltersSeePathsBeforeTheScrub(t *testing.T) {
	p, _ := newTestPublisher(t)
	p.ScrubPaths = true
	id := insertToolFact(t, p, "[Read] /Users/alice/clients/acme/contract.md\nterms")
	writeProjectIgnore(t, p.Root, "team-memories", "d//Users/alice/clients/\n")
	if _, err := p.Share([]string{string(id)}, "team-memories"); err == nil || !strings.Contains(err.Error(), "drop rule") {
		t.Fatalf("a drop rule on a home path must still block, got %v", err)
	}

	// With no such rule, the same share ships the path scrubbed.
	q, _ := newTestPublisher(t)
	q.ScrubPaths = true
	id = insertToolFact(t, q, "[Read] /Users/alice/notes/plan.md\nok")
	res, err := q.Share([]string{string(id)}, "team-memories")
	if err != nil {
		t.Fatal(err)
	}
	got, _ := q.LoadFacts(res.FactIDs)
	if len(got) != 1 || !strings.Contains(got[0].Content, "~/notes/plan.md") || strings.Contains(got[0].Content, "alice") {
		t.Errorf("shipped %q, want the path scrubbed", got)
	}
}
