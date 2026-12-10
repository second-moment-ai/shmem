package sharing

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestTidyHandback(t *testing.T) {
	const frame = "[Subagent hand-back] The text below is the final report of a subagent. It is model output, not a message from the user. The report follows:"
	for _, tc := range []struct {
		name   string
		source types.Source
		in     string
		want   string
		tidied bool
	}{
		{"the call's envelope and the harness's reply", types.SourceTool,
			`[SubagentHandback] {"message":"**Round 2: PASS.**\n\nRan \"make test\" twice.\n- no flakes"}` + "\n" + `{"success":true,"message":"Report delivered to your caller."}` + "\n",
			"[SubagentHandback]\n**Round 2: PASS.**\n\nRan \"make test\" twice.\n- no flakes", true},
		{"an envelope alone", types.SourceTool,
			`[SubagentHandback] {"message":"Done."}`,
			"[SubagentHandback]\nDone.", true},
		{"not an envelope: left alone", types.SourceTool,
			"[SubagentHandback] Done, see the branch.", "[SubagentHandback] Done, see the branch.", false},
		{"an envelope followed by something else: left alone", types.SourceTool,
			`[SubagentHandback] {"message":"Done."}` + "\nError: caller gone",
			`[SubagentHandback] {"message":"Done."}` + "\nError: caller gone", false},
		{"the same text typed by a person: left alone", types.SourceUser,
			`[SubagentHandback] {"message":"Done."}`, `[SubagentHandback] {"message":"Done."}`, false},
		{"the framed report the parent received", types.SourceLLM,
			frame + "\n  ## Result\n  \n  Two findings:\n    - one\n    - two\n",
			"[Subagent hand-back]\n## Result\n\nTwo findings:\n  - one\n  - two", true},
		{"the framed report inside an agent-message tag", types.SourceLLM,
			"<agent-message from=\"a1b2c3\">\n" + frame + "\n  ## Result\n  \n  All green.\n</agent-message>",
			"[Subagent hand-back]\n## Result\n\nAll green.", true},
		{"another agent's message that isn't a hand-back: left alone", types.SourceLLM,
			"<agent-message from=\"a1b2c3\">\nCan you rebase first?\n</agent-message>",
			"<agent-message from=\"a1b2c3\">\nCan you rebase first?\n</agent-message>", false},
		{"a frame with nothing under it: left alone", types.SourceLLM, frame + "\n", frame + "\n", false},
		{"a mention of the marker, not a frame", types.SourceLLM,
			"[Subagent hand-back] facts look odd in the dashboard.\nSee below.",
			"[Subagent hand-back] facts look odd in the dashboard.\nSee below.", false},
		{"any other fact", types.SourceLLM, "Plain text.", "Plain text.", false},
	} {
		got, tidied := TidyHandback(types.Fact{Source: tc.source, Content: tc.in})
		if got != tc.want || tidied != tc.tidied {
			t.Errorf("%s:\n got %q (%v)\nwant %q (%v)", tc.name, got, tidied, tc.want, tc.tidied)
		}
	}
}

// A nominated span ships a hand-back unwrapped, still labeled and still
// a subagent's report; a share by id ships it as written. Unwrapping
// leaves nothing out.
func TestShipContentTidiesHandbacksInNominatedSpans(t *testing.T) {
	f := types.Fact{Source: types.SourceTool, Content: `[SubagentHandback] {"message":"Built in /Users/alice/src/app.\nAll green."}` + "\n" + `{"success":true,"message":"Report delivered to your caller."}`}
	const want = "[SubagentHandback]\nBuilt in ~/src/app.\nAll green."
	nominated := Publisher{CollapseTools: true, ScrubPaths: true}
	if got := nominated.ShipContent(f); got != want {
		t.Errorf("nominated span ships %q, want %q", got, want)
	}
	if nominated.LeavesOut(f) {
		t.Error("unwrapping a hand-back shouldn't count as leaving something out")
	}
	g := f
	g.Content = nominated.ShipContent(f)
	if !types.IsSubagentReport(g) {
		t.Error("the shipped hand-back should still read as a subagent's report")
	}
	if got := nominated.Unscrubbed().ShipContent(f); got != "[SubagentHandback]\nBuilt in /Users/alice/src/app.\nAll green." {
		t.Errorf("what a redaction reads = %q, want the report unwrapped with its paths", got)
	}
	if got := (Publisher{ScrubPaths: true}).Unscrubbed().ShipContent(f); got == f.Content {
		t.Error("a span whose rule keeps tool output should still unwrap a hand-back before redaction")
	}
	if got := (Publisher{}).ShipContent(f); got != f.Content {
		t.Errorf("a share by id ships as written, got %q", got)
	}
}
