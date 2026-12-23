package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Hook glue for the push prototype (see internal/push). Hooks never
// wait on recall or a model: delivery is a file rename and read, and a
// check runs in a detached `shmem hook push-check`. With SHMEM_PUSH
// unset none of this does anything.

const (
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

	res, err := memDB.Recall(activity, pushRecallPool, 0)
	if err != nil {
		return fmt.Errorf("push-check: recall: %w", err)
	}
	state := push.LoadState(root, session)
	cands := pushCandidatesFrom(res, session, projects.ResolveProjectTagFromCwd(cwd), state.Pushed, time.Now())
	if len(cands) == 0 {
		return nil
	}

	reply, err := l.Generate(push.JudgePrompt(activity, cands))
	if err != nil {
		return fmt.Errorf("push-check: judge: %w", err)
	}
	notes := push.ParseVerdicts(reply, cands, state.Pushed, trigger)
	if len(notes) == 0 {
		return nil
	}
	if err := push.Enqueue(root, session, notes); err != nil {
		return err
	}
	// Reload before saving: the hooks bump the tool-use count meanwhile.
	state = push.LoadState(root, session)
	for _, n := range notes {
		state.Pushed[n.FactID] = true
	}
	return push.SaveState(root, session, state)
}

// pushCandidatesFrom picks the facts the judge sees: ones some index
// matched, in the session's project, said by a person or an agent (tool
// output is too noisy to interrupt with), not already pushed, and not
// the session's own last half hour.
func pushCandidatesFrom(res types.RecallResult, session, project string, pushed map[string]bool, now time.Time) []push.Candidate {
	var out []push.Candidate
	for _, f := range res.Facts {
		if res.Unmatched[f.ID] || pushed[string(f.ID)] {
			continue
		}
		if f.Source != types.SourceUser && f.Source != types.SourceLLM {
			continue
		}
		if project != "" && f.Project != "" && f.Project != project {
			continue
		}
		if f.Metadata["session_id"] == session && now.Sub(f.Timestamp) < sameSessionQuiet {
			continue
		}
		out = append(out, push.Candidate{FactID: string(f.ID), When: f.Timestamp, Content: f.Content})
		if len(out) == pushCandidates {
			break
		}
	}
	return out
}
