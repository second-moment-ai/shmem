package sharing

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestScrubLinks(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"trailer", "fix: retry the upload\n\nThe first attempt timed out.\n\nClaude-Session: https://claude.ai/code/session_01AbC\nCo-Authored-By: Bot <bot@example.com>",
			"fix: retry the upload\n\nThe first attempt timed out.\n\nCo-Authored-By: Bot <bot@example.com>"},
		{"trailer last", "fix: retry the upload\n\nClaude-Session: https://claude.ai/code/session_01AbC",
			"fix: retry the upload"},
		{"bare line", "Summary of the change.\n\nhttps://claude.ai/code/session_01AbC_dEf", "Summary of the change."},
		{"bare line between", "one\n\nhttps://claude.ai/code/session_01AbC\n\ntwo", "one\n\ntwo"},
		{"line behind an emoji", "Body.\n\n🤖 https://claude.ai/code/session_01AbC\n", "Body.\n"},
		{"markdown link alone", "Body.\n\n- [Session](https://claude.ai/code/session_01AbC)", "Body."},
		{"markdown link in a sentence", "The plan is in [the design page](https://claude.ai/artifact/1b2c3d4e-0000-4000-8000-123456789abc), section 2.",
			"The plan is in [the design page]([url]), section 2."},
		{"mid-sentence", "I worked on it in https://claude.ai/code/session_01AbC. Then stopped.", "I worked on it in [url]. Then stopped."},
		{"artifact with query", "See https://claude.ai/artifact/1b2c3d4e?v=2 for the chart", "See [url] for the chart"},
		{"no scheme", "at claude.ai/code/session_01AbC, yesterday", "at [url], yesterday"},
		{"call line", `[Bash] git commit -m "fix" -m "Claude-Session: https://claude.ai/code/session_01AbC"`,
			`[Bash] git commit -m "fix" -m "Claude-Session: [url]"`},
		{"only the link", "https://claude.ai/code/session_01AbC", "[url]"},
		{"routine", "It runs nightly from https://claude.ai/code/routines/trig_01AbC now.", "It runs nightly from [url] now."},
		{"routine line", "Scheduled.\n\nhttps://claude.ai/code/routines/trig_01AbC", "Scheduled."},
		// A placeholder already in the text is the author's: left alone.
		{"a literal placeholder line", "[url]\nbase = \"https://example.com\"", "[url]\nbase = \"https://example.com\""},
		// Left alone: other pages on the same site, other sites.
		{"other pages", "Docs at https://claude.ai/login and https://example.com/code/session_1", "Docs at https://claude.ai/login and https://example.com/code/session_1"},
		{"no links", "nothing to see\n\nhere", "nothing to see\n\nhere"},
	} {
		if got := ScrubLinks(tc.in); got != tc.want {
			t.Errorf("%s: ScrubLinks(%q) = %q, want %q", tc.name, tc.in, got, tc.want)
		}
	}
}

// A commit message a collapsed call keeps ships without its session
// trailer, as a stand-in: the author's own copy keeps it.
func TestShareScrubsSessionLinksThroughAStandIn(t *testing.T) {
	p, _ := newTestPublisher(t)
	p.CollapseTools, p.ScrubPaths = true, true
	const call = "[Bash] git commit -F - <<'EOF'\nfix: retry the upload\n\nClaude-Session: https://claude.ai/code/session_01AbC\nEOF\n[main 1a2b3c4] fix: retry the upload"
	id := insertToolFact(t, p, call)
	shipped, _, err := p.PreviewShip(mustLoad(t, p, string(id)), "team-memories")
	if err != nil {
		t.Fatal(err)
	}
	if len(shipped) != 1 || strings.Contains(shipped[0].Content, "claude.ai") || strings.Contains(shipped[0].Content, "Claude-Session") {
		t.Fatalf("the preview shows the session link: %+v", shipped)
	}
	res, err := p.Share([]string{string(id)}, "team-memories")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.FactIDs) != 1 || res.FactIDs[0] == string(id) {
		t.Fatalf("shared %v, want a stand-in for %s", res.FactIDs, id)
	}
	got := mustLoad(t, p, res.FactIDs[0])
	if got[0].Content != shipped[0].Content || !strings.Contains(got[0].Content, "fix: retry the upload") {
		t.Errorf("shared %q, want what the preview showed (%q)", got[0].Content, shipped[0].Content)
	}
	if own := mustLoad(t, p, string(id)); own[0].Content != call {
		t.Errorf("the author's copy changed: %q", own[0].Content)
	}

	// A share by id is as written.
	if got := (Publisher{}).ShipContent(types.Fact{Content: "see https://claude.ai/code/session_01AbC now"}); !strings.Contains(got, "session_01AbC") {
		t.Errorf("a share by id must ship as written, got %q", got)
	}
}

func mustLoad(t *testing.T, p Publisher, ids ...string) []types.Fact {
	t.Helper()
	facts, err := p.LoadFacts(ids)
	if err != nil || len(facts) != len(ids) {
		t.Fatalf("loading %v: %v (%d facts)", ids, err, len(facts))
	}
	return facts
}

// A redaction that took a link standing alone leaves a line that is
// only the placeholder; it goes. A line the source already had stays.
func TestDropLonePlaceholders(t *testing.T) {
	for _, tc := range []struct{ name, redacted, source, want string }{
		{"a redaction's lone placeholder", "one\n\n[url]\n\ntwo", "one\n\nhttps://example.com/private\n\ntwo", "one\n\ntwo"},
		{"behind a bullet", "Links:\n- [url]\n- https://example.com/a", "Links:\n- https://example.com/b\n- https://example.com/a", "Links:\n- https://example.com/a"},
		{"in a sentence", "See [url] for the chart", "See https://example.com/c for the chart", "See [url] for the chart"},
		{"the source's own line", "[url]\nbase = \"[redacted]\"", "[url]\nbase = \"https://example.com\"", "[url]\nbase = \"[redacted]\""},
		{"nothing else left", "[url]", "https://example.com/private", "[url]"},
		{"no placeholder", "plain", "plain", "plain"},
	} {
		if got := DropLonePlaceholders(tc.redacted, tc.source); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}
