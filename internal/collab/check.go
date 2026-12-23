package collab

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

// One conflict detector, two callers: the CLI's push-check hook
// (cli/push_hooks.go), and the MCP server's tool results for clients
// that have no hooks (mcpserver/push_nudges.go). Both pick candidates
// with PickCandidates and judge them with Judge, so a clash is decided
// the same way whichever path finds it.

const (
	// MaxCandidates is how many facts the judge sees.
	MaxCandidates = 12
	// MaxShareCandidates is how many of them may come from the
	// recent-shares recall.
	MaxShareCandidates = 4
	// SameSessionQuiet leaves out the session's own recent facts: the
	// agent still has them in context.
	SameSessionQuiet = 30 * time.Minute
)

// PickCandidates picks the facts the judge sees, already scoped to the
// session's project and spaces: first up to MaxShareCandidates
// teammates' facts from the recent-shares recall, then the main recall.
// It keeps facts some index matched, said by a person or an agent (tool
// output is too noisy to interrupt with), not in skip (already pushed,
// or named by an open conflict thread), not a nudge or conflict (those
// reach the agent through the collab path), and not the session's own
// last half hour. session may be "" when the caller has no session id
// on its facts (an MCP client).
func PickCandidates(recentShared []types.Fact, sharedUnmatched map[types.FactID]bool, facts []types.Fact, unmatched map[types.FactID]bool,
	session string, skip map[string]bool, mine func(types.Fact) bool, now time.Time) []push.Candidate {
	var out []push.Candidate
	seen := map[types.FactID]bool{}
	add := func(f types.Fact, unmatched map[types.FactID]bool, onlyTeammates bool) bool {
		if seen[f.ID] || unmatched[f.ID] || skip[string(f.ID)] {
			return false
		}
		if f.Source != types.SourceUser && f.Source != types.SourceLLM {
			return false
		}
		if IsCollab(f) {
			return false
		}
		if session != "" && f.Metadata["session_id"] == session && now.Sub(f.Timestamp) < SameSessionQuiet {
			return false
		}
		from := ""
		if !mine(f) {
			from = cmp.Or(f.OwnerUser, f.CallerUser)
		}
		if onlyTeammates && from == "" {
			return false
		}
		seen[f.ID] = true
		out = append(out, push.Candidate{FactID: string(f.ID), When: f.Timestamp, Content: f.Content, From: from})
		return true
	}
	shares := 0
	for _, f := range recentShared {
		if shares == MaxShareCandidates {
			break
		}
		if add(f, sharedUnmatched, true) {
			shares++
		}
	}
	for _, f := range facts {
		if len(out) >= MaxCandidates {
			break
		}
		add(f, unmatched, false)
	}
	return out
}

// ErrJudgeTimeout is Judge's error when the model did not answer in
// time.
var ErrJudgeTimeout = errors.New("push judge timed out")

// Judge asks l whether any candidate should interrupt an agent doing
// activity, and returns the notes that pass (push.ParseVerdicts). It
// gives up when ctx is done: the model call keeps running in the
// background and its answer is dropped, so a caller with a deadline
// never waits past it. No candidates, or a model that can't generate,
// is no notes and no error.
func Judge(ctx context.Context, l llm.LLM, activity string, cands []push.Candidate, skip map[string]bool, trigger string) ([]push.Note, error) {
	if len(cands) == 0 || l == nil || !l.CanGenerate() {
		return nil, nil
	}
	type answer struct {
		reply string
		err   error
	}
	ch := make(chan answer, 1)
	go func() {
		r, err := l.Generate(push.JudgePrompt(activity, cands))
		ch <- answer{r, err}
	}()
	select {
	case a := <-ch:
		if a.err != nil {
			return nil, a.err
		}
		return push.ParseVerdicts(a.reply, cands, skip, trigger), nil
	case <-ctx.Done():
		return nil, ErrJudgeTimeout
	}
}
