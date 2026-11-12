package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sync"
)

// A new machine's first pull catches up on the account's last 30 days;
// the rest of its history downloads in a detached `shmem pull
// --history` (sync.DownloadHistory), so it survives the login (or the
// agent session that ran it) ending. `shmem status` shows its progress.

// historyDownloadTimeout bounds one detached history download. The
// cursor persists per page, so a download cut short resumes on the
// next login or pull.
const historyDownloadTimeout = 2 * time.Hour

// startHistoryDownload is login's entry point: it records that this
// machine should have the account's whole history and starts the
// detached download unless one is running or it already finished.
// Reports whether older memories are downloading, for
// catchUpResultLines. Never dials; a failure to record or spawn only
// warns, and the next login or pull resumes.
//
// A variable so login's tests can stub it.
var startHistoryDownload = func(remoteName string) bool {
	needed, err := sync.RequestHistoryDownload(remoteName)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: couldn't start downloading older memories: %v\nRun `shmem pull` to retry.\n", err)
		return false
	}
	if !needed {
		return false
	}
	if !sync.HistoryNeedsResume(remoteName, false) {
		return true // already running
	}
	if err := spawnHistoryDownload(remoteName); err != nil {
		fmt.Fprintf(os.Stderr, "warning: couldn't start downloading older memories: %v\nRun `shmem pull` to retry.\n", err)
		return false
	}
	return true
}

// resumeHistoryDownload restarts a history download that was requested
// but stopped before finishing. auto marks a background caller, which
// leaves a recently failed download alone for a while. Machines that
// never requested one (signed in before the download existed) are left
// as they are.
func resumeHistoryDownload(remoteName string, auto bool) {
	if !sync.HistoryNeedsResume(remoteName, auto) {
		return
	}
	_ = spawnHistoryDownload(remoteName)
}

// spawnHistoryDownload starts the detached download. A variable so
// tests can observe spawns without starting processes.
var spawnHistoryDownload = func(remoteName string) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"pull", "--history"}
	if remoteName != "" {
		args = append(args, remoteName)
	}
	c := exec.Command(exe, args...)
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}

// runHistoryDownload is `shmem pull --history`: the detached download,
// silent, a no-op when another process is running it. The outcome is
// recorded for `shmem status`, which is where anyone looks.
func runHistoryDownload(remoteName string, timeout time.Duration) error {
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return nil
	}
	defer memDB.Close()
	synced, closer := openHostedSyncFor(memDB, remoteName)
	if synced == nil {
		return nil
	}
	defer closer()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	_, _ = synced.RefreshAccount(ctx)
	_ = synced.DownloadHistory(ctx, nil)
	return nil
}

// catchUpResultLines are login's result lines after the 30-day
// catch-up: how many memories arrived and from which machines, and,
// when older ones are still downloading, where to see when that ends.
// n counts memories added by the catch-up; machines names the machines
// they were written on (PullPageStats.Machines), this one excluded.
func catchUpResultLines(n int, machines []string, olderDownloading bool) []string {
	var first string
	switch n {
	case 0:
		first = "✓ caught up on the last 30 days: no memories there yet"
	case 1:
		first = "✓ caught up on the last 30 days: 1 memory"
	default:
		first = fmt.Sprintf("✓ caught up on the last 30 days: %s memories", sync.FormatCount(n))
	}
	if n > 0 {
		if from := machineList(machines, shortHostname()); from != "" {
			first += " from " + from
		}
	}
	lines := []string{first}
	if olderDownloading {
		lines = append(lines, "· older memories are downloading in the background. shmem status shows when it's done")
	}
	return lines
}

// machineList names up to two machines, then a count of the rest,
// leaving out self and repeats: "a", "a and b", "a, b and 3 more".
func machineList(machines []string, self string) string {
	var names []string
	seen := map[string]bool{self: true, "": true}
	for _, m := range machines {
		if !seen[m] {
			seen[m] = true
			names = append(names, m)
		}
	}
	switch len(names) {
	case 0:
		return ""
	case 1:
		return names[0]
	case 2:
		return names[0] + " and " + names[1]
	default:
		return fmt.Sprintf("%s, %s and %d more", names[0], names[1], len(names)-2)
	}
}
