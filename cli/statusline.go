package cli

import (
	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/statusline"
)

// newStatuslineCmd documents `shmem statusline` in the command tree.
// cmd/shmem runs statusline.Main before building this tree, so the
// harness's call never pays for the CLI's setup; this RunE is reached
// only through a wrapper that calls Execute directly.
func newStatuslineCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "statusline",
		Short: "Print one status line for an agent harness (Claude Code's statusLine)",
		Long: `Reads the harness's status-line JSON on stdin and prints one line about
this session's memory, for example:

  shmem ● 42 saved · 3 asks (2 used)

The mark is green normally, a yellow ! after a capture failure in the
last 30 minutes, and a hollow ○ while incognito (SHMEM_INCOGNITO) is on.
It never fails: on any error it prints "shmem". NO_COLOR or
SHMEM_STATUSLINE_COLOR=off turns colour off.

shmem install sets it as Claude Code's statusLine when that slot is free;
shmem install --no-statusline removes it.`,
		Args: cobra.ArbitraryArgs,
		Run:  func(cmd *cobra.Command, args []string) { statusline.Main() },
	}
}
