package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/collab"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Hook glue for the push prototype (see internal/push). Hooks never
// wait on recall or a model: delivery is a file rename and read, and a
// check runs in a detached `shmem hook push-check`. With SHMEM_PUSH
// unset none of this does anything.

const (
	// pushPullBudget bounds the pull a check makes before it recalls.
	pushPullBudget = 8 * time.Second
	// pushEveryDefault is how many tool uses pass between checks when
	// SHMEM_PUSH_EVERY is unset.
	pushEveryDefault = 8
	// maxActivityChars bounds what a check is asked about.
	maxActivityChars = 4000
	// pushRecallPool is how many facts recall returns before filtering.
	pushRecallPool = 40
	// pushCandidates is how many facts the judge sees.
	pushCandidates = 12
	// sameSessionQuiet leaves out the session's own recent facts: the
	// agent still has them in context.
	sameSessionQuiet = 30 * time.Minute
)

// takePushContext returns the session's queued notes, formatted as
// additionalContext, and logs them as delivered ("" if none).
func takePushContext(session, hook string) string {
	if !push.Enabled() || session == "" {
		return ""
	}
	root := projects.GetShmemRoot()
	notes := push.Take(root, session)
	// Notes from teammates' agents wait in the user queue for whichever
	// session's hook comes first (internal/collab).
	notes = append(notes, push.TakeUser(root)...)
	if len(notes) == 0 {
		return ""
	}
	_ = push.LogDelivered(root, session, hook, notes)
	return push.Format(notes)
}

// deliverPushToolContext prints the PostToolUse hook JSON carrying the
// session's queued notes, if any.
func deliverPushToolContext(session string) {
	text := takePushContext(session, "PostToolUse")
	if text == "" {
		return
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{
		"hookSpecificOutput": map[string]any{
			"hookEventName":     "PostToolUse",
			"additionalContext": text,
		},
	})
}

// pushEvery is the tool-use interval between checks.
func pushEvery() int {
	if n, err := strconv.Atoi(os.Getenv("SHMEM_PUSH_EVERY")); err == nil && n > 0 {
		return n
	}
	return pushEveryDefault
}

// maybeSpawnPushCheck starts a detached check of activity for the
// session. It must stay cheap: a file write and a spawn.
func maybeSpawnPushCheck(session, cwd, trigger, activity string) {
	if !push.Enabled() || session == "" || activity == "" {
		return
	}
	root := projects.GetShmemRoot()
	if len(activity) > maxActivityChars {
		activity = activity[len(activity)-maxActivityChars:]
	}
	actPath := filepath.Join(push.Dir(root), session+".activity.txt")
	if err := os.MkdirAll(push.Dir(root), 0o700); err != nil {
		return
	}
	if err := os.WriteFile(actPath, []byte(activity), 0o600); err != nil {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	c := exec.Command(exe, "hook", "push-check", "--session", session, "--cwd", cwd, "--trigger", trigger)
	c.Dir = cwd
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return
	}
	c.Process.Release()
}

func newHookPushCheckCmd() *cobra.Command {
	var session, cwd, trigger string
	cmd := &cobra.Command{
		Use:    "push-check",
		Short:  "Check a session's activity against memory and queue interrupts (push prototype)",
		Hidden: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if !push.Enabled() {
				return nil
			}
			return runPushCheck(session, cwd, trigger)
		},
	}
	cmd.Flags().StringVar(&session, "session", "", "Session id")
	cmd.Flags().StringVar(&cwd, "cwd", "", "Session working directory")
	cmd.Flags().StringVar(&trigger, "trigger", "", "What started the check (prompt, tools)")
	return cmd
}

func runPushCheck(session, cwd, trigger string) error {
	root := projects.GetShmemRoot()
	release, ok := push.TryLock(root, session)
	if !ok {
		return nil // a check for this session is already running
	}
	defer release()

	// Scope resolves the session's project from the working directory,
	// as `shmem ask` run there would.
	if cwd != "" {
		if err := os.Chdir(cwd); err != nil {
			return nil
		}
	}

	actPath := filepath.Join(push.Dir(root), session+".activity.txt")
	act, err := os.ReadFile(actPath)
	if err != nil || len(act) == 0 {
		return nil
	}
	activity := string(act)

	l := getLLM()
	if !l.CanGenerate() {
		return nil
	}
	memDB, err := db.Open(projects.GetActiveDBPath(), l, nil)
	if err != nil {
		return fmt.Errorf("push-check: open MemoryDB: %w", err)
	}
	defer memDB.Close()

	// Pull first, so a teammate's share made since this machine last
	// synced is a candidate: the judge is where conflicts between
	// teammates are found (internal/collab), and a clash is usually
	// raised by whoever speaks second, moments after the first.
	if synced, closer := openHostedSync(memDB); synced != nil {
		// Wait for a sync already running: the prompt hook starts one
		// at the same moment, and skipping would judge stale data.
		ctx, cancel := context.WithTimeout(context.Background(), pushPullBudget)
		_ = synced.PullThenRead(ctx, sync.PullOptions{Wait: true})
		cancel()
		closer()
	}

	// The session's project plus the shared spaces it mirrors and
	// teammates' facts in own projects: the scope `shmem ask` uses.
	// A shared fact carries only its space's membership, so a filter on
	// the session's project alone would never see a teammate's share.
	scope := scopingFlags{}
	if err := scope.validate(); err != nil {
		return nil
	}
	scope.LoadSets(memDB.Store)
	mine := scope.ownedByMe

	now := time.Now()
	var queued []push.Note
	state := push.LoadState(root, session)

	res, err := memDB.Recall(activity, pushRecallPool, 0)
	if err != nil {
		return fmt.Errorf("push-check: recall: %w", err)
	}
	// Recent shares compete with the whole store in the main recall, so
	// they get a pool of their own.
	var shared types.RecallResult
	if len(scope.spaces) > 0 {
		shared, _ = memDB.Recall(activity, pushRecallPool, 0, db.RecallOptions{Since: now.Add(-recentShareWindow)})
	}
	if !state.Digested {
		related := map[types.FactID]bool{}
		for _, f := range scope.apply(shared.Facts) {
			if !shared.Unmatched[f.ID] && !mine(f) {
				related[f.ID] = true
			}
		}
		if n := sharesDigest(memDB, l, activity, &scope, related, root, now); n != nil {
			queued = append(queued, *n)
		}
	}
	// Facts already pushed to this session, and facts an open conflict
	// thread names: that clash has been raised, and the thread is where
	// it gets settled (internal/collab).
	skip := collab.FlaggedIDs(memDB)
	for id := range state.Pushed {
		skip[id] = true
	}
	cands := pushCandidatesFrom(scope.apply(shared.Facts), shared.Unmatched, scope.apply(res.Facts), res.Unmatched, session, skip, mine, now)

	// SHMEM_PUSH_DEBUG=1 logs each check's candidates and the judge's
	// reply to push/debug.log (a detached check has no stderr).
	debug := os.Getenv("SHMEM_PUSH_DEBUG") != ""
	if debug {
		if f, err := os.OpenFile(filepath.Join(push.Dir(root), "debug.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			defer f.Close()
			os.Stderr = f
		}
		fmt.Fprintf(os.Stderr, "\n== %s session=%s trigger=%s activity=%q\n", now.Format(time.RFC3339), session, trigger, collab.Snippet(activity, 120))
		fmt.Fprintf(os.Stderr, "push-check: %d recalled, %d recent shared, %d candidates\n", len(res.Facts), len(shared.Facts), len(cands))
		for _, c := range cands {
			fmt.Fprintf(os.Stderr, "  cand %s from=%q %s\n", c.FactID[:8], c.From, collab.Snippet(c.Content, 80))
		}
	}
	var escalated []string
	if len(cands) > 0 {
		reply, err := l.Generate(push.JudgePrompt(activity, cands))
		if err != nil {
			return fmt.Errorf("push-check: judge: %w", err)
		}
		if debug {
			fmt.Fprintf(os.Stderr, "push-check: judge (%T) replied %q\n", l, reply)
		}
		notes := push.ParseVerdicts(reply, cands, skip, trigger)
		if trigger == "prompt" {
			notes, escalated = escalateConflicts(memDB, session, cands, notes)
		}
		queued = append(queued, notes...)
	}
	if len(queued) == 0 && state.Digested {
		return nil
	}
	if err := push.Enqueue(root, session, queued); err != nil {
		return err
	}
	// Reload before saving: the hooks bump the tool-use count meanwhile.
	state = push.LoadState(root, session)
	state.Digested = true
	for _, n := range queued {
		if n.FactID != "" {
			state.Pushed[n.FactID] = true
		}
	}
	for _, id := range escalated {
		state.Pushed[id] = true
	}
	return push.SaveState(root, session, state)
}

// escalateConflicts makes a conflict thread (internal/collab) of each
// note the judge raised about a teammate's fact, when what clashed with
// it is something the user just said: the prompt that started this
// check, captured into a project the teammate can read. The teammate's
// agent then hears about it too, and either side can resolve it. A
// clash with what the agent is doing, or with a prompt captured into
// the default project, stays a private interrupt. It returns the notes,
// the escalated ones replaced by their conflict notes, and the
// teammates' fact ids it escalated.
func escalateConflicts(memDB *db.MemoryDB, session string, cands []push.Candidate, notes []push.Note) ([]push.Note, []string) {
	from := map[string]string{}
	for _, c := range cands {
		from[c.FactID] = c.From
	}
	var escalated []string
	var mineFact *types.Fact
	var write collab.Writer
	for i, n := range notes {
		if from[n.FactID] == "" || os.Getenv("SHMEM_COLLAB") == "off" {
			continue
		}
		theirs, err := memDB.Get(types.FactID(n.FactID))
		if err != nil || theirs == nil {
			continue
		}
		if mineFact == nil {
			if mineFact = latestPrompt(memDB, session); mineFact == nil {
				return notes, escalated
			}
		}
		if p := mineFact.Project; p == "" || p == "default" || strings.Contains(p, "/") {
			return notes, escalated
		}
		if write == nil {
			synced, closer := openHostedSync(memDB)
			if synced == nil {
				return notes, escalated
			}
			defer closer()
			write = func(f types.Fact) error {
				f.CallerUser = os.Getenv("SHMEM_CALLER_USER")
				f.CallerAgent = "shmem-push"
				_, err := synced.InsertFact(f)
				return err
			}
		}
		c, err := collab.Escalate(*theirs, *mineFact, n.Text, write)
		if err != nil {
			continue
		}
		c.Trigger = n.Trigger
		notes[i] = c
		escalated = append(escalated, n.FactID)
	}
	return notes, escalated
}

// latestPrompt is the user prompt this session just saved: the check
// starts before the hook writes it, so it waits a few seconds for it.
func latestPrompt(memDB *db.MemoryDB, session string) *types.Fact {
	deadline := time.Now().Add(5 * time.Second)
	for {
		facts, err := memDB.Store.FactsSince(time.Now().Add(-2*time.Minute), 200, "")
		if err == nil {
			var best *types.Fact
			for i, f := range facts {
				if f.Source == types.SourceUser && f.Metadata["session_id"] == session &&
					(best == nil || f.Timestamp.After(best.Timestamp)) {
					best = &facts[i]
				}
			}
			if best != nil {
				return best
			}
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(250 * time.Millisecond)
	}
}

const (
	// recentShareWindow is how far back the shares-only recall looks.
	recentShareWindow = 14 * 24 * time.Hour
	// maxShareCandidates is how many of the judge's candidates may come
	// from that recall.
	maxShareCandidates = 4
	// digestFallback is the first digest's window.
	digestFallback = 7 * 24 * time.Hour
	// maxDigestCandidates is how many related shares the digest judge
	// sees, newest first.
	maxDigestCandidates = 15
	// digestScanLimit bounds the share events read per space for a digest.
	digestScanLimit = 500
)

// sharesDigest names the shares teammates made into the scope's spaces
// since the last digest that bear on the session: those holding a fact
// in related, the session's recall over recent shares. Newest first,
// with the count of all shares. It moves the digest cursor whether or
// not one is related, and is nil when none is. It reads the spaces'
// share events, one per share, the way `shmem share log` does.
//
// A team with share rules shares hundreds of times a week, so an
// ungated digest would arrive every session naming unrelated work, and
// a keyword match alone still names loosely related shares: a model
// picks the ones that bear on the task, by title, and usually none.
func sharesDigest(memDB *db.MemoryDB, l llm.LLM, activity string, scope *scopingFlags, related map[types.FactID]bool, root string, now time.Time) *push.Note {
	if len(scope.spaces) == 0 {
		return nil
	}
	since := push.DigestSince(root, now, digestFallback)
	var shares []push.Share
	var when []time.Time
	total := 0
	for _, sp := range scope.spaces {
		facts, err := memDB.Store.FactsSinceMatching(since, digestScanLimit, sp, types.MetaFilter{"kind": {"share-event"}})
		if err != nil {
			continue
		}
		for _, ev := range facts {
			actor := ev.Metadata["actor"]
			if ev.Metadata["event"] != "share" || actor == "" || actor == scope.CallerUser || actor == scope.Account || scope.ownedByMe(ev) {
				continue
			}
			var ids []types.FactID
			for _, id := range strings.Split(ev.Metadata["fact_ids"], ",") {
				if id = strings.TrimSpace(id); id != "" {
					ids = append(ids, types.FactID(id))
				}
			}
			total++
			hit := false
			for _, id := range ids {
				if related[id] {
					hit = true
					break
				}
			}
			if !hit {
				continue
			}
			held, _ := memDB.Store.GetMany(ids)
			title := sharing.ShareTitle(held)
			if !push.UsableTitle(title) {
				continue // retracted since, or a title that says nothing
			}
			shares = append(shares, push.Share{By: actor, Space: sp, Title: title, Facts: len(ids)})
			when = append(when, ev.Timestamp)
		}
	}
	// Newest first, so the digest names the latest shares.
	idx := make([]int, len(shares))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return when[idx[a]].After(when[idx[b]]) })
	ordered := make([]push.Share, len(shares))
	for i, k := range idx {
		ordered[i] = shares[k]
	}
	if total > 0 {
		_ = push.MarkDigested(root, now)
	}
	if len(ordered) == 0 {
		return nil
	}
	if len(ordered) > maxDigestCandidates {
		ordered = ordered[:maxDigestCandidates]
	}
	reply, err := l.Generate(push.DigestPrompt(activity, ordered))
	if err != nil {
		return nil
	}
	return push.DigestNote(push.ParsePicks(reply, ordered), total, since)
}

// pushCandidatesFrom picks the facts the judge sees, already scoped to
// the session's project and spaces: first up to maxShareCandidates
// teammates' facts from the recent-shares recall, then the main recall.
// It keeps facts some index matched, said by a person or an agent (tool
// output is too noisy to interrupt with), not already pushed, and not
// the session's own last half hour.
func pushCandidatesFrom(recentShared []types.Fact, sharedUnmatched map[types.FactID]bool, facts []types.Fact, unmatched map[types.FactID]bool,
	session string, pushed map[string]bool, mine func(types.Fact) bool, now time.Time) []push.Candidate {
	var out []push.Candidate
	seen := map[types.FactID]bool{}
	add := func(f types.Fact, unmatched map[types.FactID]bool, onlyTeammates bool) bool {
		if seen[f.ID] || unmatched[f.ID] || pushed[string(f.ID)] {
			return false
		}
		if f.Source != types.SourceUser && f.Source != types.SourceLLM {
			return false
		}
		// Nudges and conflicts reach the agent through the collab path;
		// judging them again would push the same thing twice.
		if collab.IsCollab(f) {
			return false
		}
		if f.Metadata["session_id"] == session && now.Sub(f.Timestamp) < sameSessionQuiet {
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
		if shares == maxShareCandidates {
			break
		}
		if add(f, sharedUnmatched, true) {
			shares++
		}
	}
	for _, f := range facts {
		if len(out) >= pushCandidates {
			break
		}
		add(f, unmatched, false)
	}
	return out
}
