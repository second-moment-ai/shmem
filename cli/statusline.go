package cli

import (
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/statusline"
)

// newStatuslineCmd documents `shmem statusline` in the command tree.
// cmd/shmem runs statusline.Main before building this tree, so the
// harness's call never pays for the CLI's setup; this RunE is reached
// only through a wrapper that calls Execute directly.
func newStatuslineCmd() *cobra.Command {
	c := &cobra.Command{
		Use:   "statusline",
		Short: "Print one status line for an agent harness (Claude Code's statusLine)",
		Long: `Reads the harness's status-line JSON on stdin and prints one line about
this session's memory, for example:

  shmem ● 42 saved · 3 asks (2 used)

The mark is green normally, a yellow ! after a capture failure in the
last 30 minutes, and a hollow ○ while incognito (SHMEM_INCOGNITO) is on.
It never fails: on any error it prints "shmem". NO_COLOR or
SHMEM_STATUSLINE_COLOR=off turns colour off.

shmem install --statusline sets it as Claude Code's statusLine when that
slot is free; shmem install --no-statusline removes it.`,
		Args: cobra.ArbitraryArgs,
		Run: func(cmd *cobra.Command, args []string) {
			if root, _ := cmd.Flags().GetString("root"); root != "" && os.Getenv("SHMEM_ROOT") == "" {
				os.Setenv("SHMEM_ROOT", root)
			}
			statusline.Main()
		},
	}
	c.Flags().String("root", "", "shmem data root to read (install sets it for a custom SHMEM_ROOT)")
	return c
}

// StatuslineFastArgs reports whether the arguments after `shmem
// statusline` let cmd/shmem take its fast path: none, or only a data root
// (--root DIR or --root=DIR).
func StatuslineFastArgs(args []string) bool {
	switch len(args) {
	case 0:
		return true
	case 1:
		return strings.HasPrefix(args[0], "--root=")
	case 2:
		return args[0] == "--root"
	}
	return false
}
