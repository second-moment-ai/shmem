package cli

import (
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// Skip reasons a hook run records in hook_runs, one per deliberate
// no-save branch of the capture hooks.
const (
	skipBadInput         = "bad_input"          // stdin unreadable or not the expected JSON
	skipEmpty            = "empty"              // no prompt or response text at all
	skipSlashCommand     = "slash_command"      // a /command, not a prompt
	skipInjected         = "injected"           // the turn was only harness framing
	skipShort            = "short"              // under the length floor
	skipDedup            = "dedup"              // another registration already claimed this event
	skipDeferred         = "deferred"           // a more specific settings level registers the hook
	skipIncognito        = "incognito"          // SHMEM_INCOGNITO
	skipOutOfScope       = "out_of_scope"       // scoped mode: not in a project on the list
	skipShmemignore      = "shmemignore"        // a .shmemignore drop rule matched
	skipEmptyAfterFilter = "empty_after_filter" // nothing left once .shmemignore redacted
	skipOversize         = "oversize"           // over types.MaxFactSize
	skipTranscript       = "transcript_error"   // the transcript could not be read
	skipNoKey            = "no_conversation"    // Antigravity: no conversation id or transcript
	skipLocked           = "locked"             // Antigravity: another Stop for the conversation is saving
	skipSubagent         = "subagent"           // Copilot CLI: a sub-agent's prompt or reply, which its Agent call records
	skipNothingNew       = "nothing_new"        // Antigravity: every turn already saved
	skipDupMessage       = "dup_message"        // the session already has a fact from this message
	skipUnknown          = "unknown"            // returned without saving and without a reason
)

// hookRun is the hook_runs record of one capture hook invocation. A hook
// process runs one invocation, so the current run is package state that
// saveToMemoryMeta and shouldSkipHookEvent can mark without threading a
// recorder through every call.
type hookRun struct {
	start     time.Time
	event     string
	agent     string
	sessionID string
	toolUseID string
	cwd       string
	reason    string
	factID    string
	shellRead string // a Bash PostToolUse's two answers (usage.ShellReadAnswer)
	logged    bool   // its row was written in a saved fact's transaction
	rowID     int64  // that row's id, for finish to update
}

var curHookRun *hookRun

// startHookRun begins recording a hook invocation for event.
func startHookRun(cmd *cobra.Command, event string) *hookRun {
	h := &hookRun{start: time.Now(), event: event, agent: resolveCallerAgent(cmd)}
	curHookRun = h
	return h
}

// payload records the ids and cwd the hook's JSON carried.
func (h *hookRun) payload(sessionID, toolUseID, cwd string) {
	if h == nil {
		return
	}
	h.sessionID, h.toolUseID, h.cwd = sessionID, toolUseID, cwd
}

// hookSkip marks the current run as skipped for reason.
func hookSkip(reason string) {
	if curHookRun != nil {
		curHookRun.reason = reason
	}
}

// hookSaved marks the current run as having saved factID.
func hookSaved(factID string) {
	if curHookRun != nil {
		curHookRun.factID = factID
	}
}

// skip is hookSkip returning nil, for `return run.skip(reason)`.
func (h *hookRun) skip(reason string) error {
	if h != nil {
		h.reason = reason
	}
	return nil
}

// row is the run's hook_runs row as it stands. err is the hook's own
// result: a non-nil one is a failed capture.
func (h *hookRun) row(err error) usage.HookRun {
	run := usage.HookRun{
		Time:       h.start,
		Agent:      h.agent,
		Event:      h.event,
		SessionID:  h.sessionID,
		ToolUseID:  h.toolUseID,
		CwdHash:    usage.HashCwd(h.cwd),
		DurationMs: time.Since(h.start).Milliseconds(),
		FactID:     h.factID,
		ShellRead:  h.shellRead,
	}
	switch {
	case err != nil:
		run.Outcome = usage.HookFailed
	case h.factID != "":
		run.Outcome = usage.HookSaved
	default:
		run.Outcome = usage.HookSkipped
		run.SkipReason = h.reason
		if run.SkipReason == "" {
			run.SkipReason = skipUnknown
		}
	}
	return run
}

// savedLog is the store.LogFn that writes the current run's row, as
// saved with factID, inside the transaction that inserts the fact (see
// store.FactStore.AddWithLog), so the fact and its hook run commit
// together. nil when there is no current run, its row is already written
// (a hook that saves several facts records the first), or usage
// recording is off.
func savedLog(factID string) store.LogFn {
	h := curHookRun
	if h == nil || h.logged || !usage.Enabled() {
		return nil
	}
	return func(x usage.DBTX) error {
		run := h.row(nil)
		run.FactID, run.Outcome, run.SkipReason = factID, usage.HookSaved, ""
		id, err := usage.InsertHookRunID(x, run)
		h.rowID = id
		return err
	}
}

// hookLogged marks the current run's row as written with its fact.
func hookLogged() {
	if curHookRun != nil {
		curHookRun.logged = true
	}
}

// finish writes the run's row (and upserts its session), best-effort,
// straight to shmem.db without opening the store (see usage.OpenWriter).
// A row already written with a saved fact is updated instead, by its id:
// to the whole hook's duration, and to failed when the hook went on to
// fail after that save. err is the hook's own result: a non-nil one is a
// failed capture.
func (h *hookRun) finish(err error) {
	if h == nil {
		return
	}
	if curHookRun == h {
		curHookRun = nil
	}
	if !usage.Enabled() {
		return
	}
	if h.logged {
		usage.RecordHookRunFinish(projects.GetActiveDBPath(), h.rowID, err != nil, time.Since(h.start).Milliseconds())
		return
	}
	usage.RecordHookRun(projects.GetActiveDBPath(), h.row(err))
}

// joinReadToolUse attributes an MCP ask/recall to the hook's session: the
// PostToolUse payload names the tool-use id the read recorded and the
// agent's current session id.
func joinReadToolUse(toolName, toolUseID, sessionID string) {
	if !usage.IsReadTool(toolName) {
		return
	}
	usage.RecordToolUseJoin(projects.GetActiveDBPath(), toolUseID, sessionID)
}

// Bounds on the uptake a capture hook settles after it saves a fact: a
// handful of its session's asks, in a short time, so the hook stays fast.
var (
	hookUptakeMax    = 4
	hookUptakeBudget = 50 * time.Millisecond
)

// hookUptake decides the uptake of session's asks whose window the fact
// just saved may have closed (see store.EvaluateUptake). Best effort: a
// hook never fails, or reports, because of uptake; what is left undecided
// is settled by a later hook or store open.
func hookUptake(st *store.FactStore, session string) {
	if st == nil || session == "" {
		return
	}
	defer func() { _ = recover() }()
	_, _ = st.EvaluateUptake(session, hookUptakeMax, hookUptakeBudget)
}
