package cli

import (
	"os"
	"time"

	"github.com/second-moment-ai/shmem/internal/stamps"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// newCLIRead starts the usage columns of a `shmem ask`'s or
// `shmem query`'s activity_log row.
// A CLI read has no client to name its session, so it takes the agent's
// session id from the environment (SHMEM_SESSION_ID, CODEX_THREAD_ID,
// CLAUDE_CODE_SESSION_ID); failing that, usage guesses from the cwd. nil
// when usage recording is off. query is the command's positional words
// joined by spaces, recorded only as usage.HashCLIJoin so the Bash hook can
// tell this read from others in the same session when it links the call
// that ran it (see claimBashRead and usage.JoinCLIRead).
func newCLIRead(kind, query, callerUser, callerAgent string) *usage.Read {
	if !usage.Enabled() {
		return nil
	}
	r := &usage.Read{
		ID:             usage.NewReadID(),
		Time:           time.Now(),
		Kind:           kind,
		Surface:        usage.SurfaceCLI,
		Agent:          callerAgent,
		RequesterUser:  callerUser,
		RequesterAgent: callerAgent,
		CLIJoinHash:    usage.HashCLIJoin(query),
	}
	if cwd, err := os.Getwd(); err == nil {
		r.CwdHash = usage.HashCwd(cwd)
		_, r.Branch = stamps.GitNow(cwd)
	}
	if id := usage.SessionFromEnv(os.Getenv); id != "" {
		r.SessionID, r.SessionSource = id, usage.SessionEnv
	}
	return r
}

// finishCLIRead stamps r's total time and returns it, for
// FactStore.LogRead, which writes it as the command's activity_log row
// (nil stays nil: the plain row). The row's status is its outcome (see
// usage.Outcome).
func finishCLIRead(r *usage.Read) *usage.Read {
	if r != nil {
		r.TotalMs = time.Since(r.Time).Milliseconds()
	}
	return r
}

// readIDOf is r's id, or "" when recording is off.
func readIDOf(r *usage.Read) string {
	if r == nil {
		return ""
	}
	return r.ID
}
