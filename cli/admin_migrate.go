package cli

import (
	"fmt"
	"github.com/second-moment-ai/shmem/internal/migrate"
	"os"
	"os/exec"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
)

func newMigrateCmd() *cobra.Command {
	var quiet, revert, all bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Bring this machine's memory up to the layout this version uses, now",
		Long: `Brings what an older version of shmem left on disk into the database:
the share log and staged nominations become tables of it, and so do your
share rules, project list, grants and other account settings. What
belongs to this machine alone (the queue of unsent writes, sync state)
stays in the files it is in, and so do groups, your .env and
.shmemignore.

You don't need to run this. Every shmem command does the same when it
first opens your memory; 'shmem upgrade' runs it so the first command
after an upgrade doesn't have to. The files this replaces are kept in the
legacy directory of your shmem directory.

Once migrated, older versions of shmem refuse to open your memory.
--revert undoes it: it writes those tables back to the files older
versions read and hands the database back to them. Install the older
version afterwards; until you do, this version refuses the database
rather than migrate it again. Running 'shmem admin migrate' without the
flag, or upgrading to a newer version, brings it back.

On a server, --all does every account: those under the root
(users/<account>), any whose keys.json entry or sign-in names a root of
its own, and the root itself when it has memory of its own. It reports
the accounts that failed. Each account also migrates when it is first used; --all
finishes the rest. Stop the server before --revert --all.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// Run by another user (root, under sudo shmem upgrade), this
			// would leave files in the store its owner cannot open. The
			// owner's next command does the same work. --all has its own
			// check, on the accounts it writes to.
			if owner, other := ownedByOther(projects.GetShmemRoot()); other && !all {
				fmt.Fprintf(cmd.OutOrStdout(), "Migration skipped: this memory belongs to %s, not the user running this. As that user, run: shmem admin migrate\n", owner)
				return nil
			}
			if all {
				return migrate.All(cmd.OutOrStdout(), projects.GetShmemRoot(), revert)
			}
			if revert {
				return migrate.Revert(cmd.OutOrStdout(), projects.ActiveLocation())
			}
			return migrate.Run(cmd.OutOrStdout(), projects.ActiveLocation(), quiet)
		},
	}
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Print nothing when there is nothing to do")
	cmd.Flags().BoolVar(&all, "all", false, "On a server's root: every account under it, and the root itself")
	cmd.Flags().BoolVar(&revert, "revert", false, "Hand your memory back to the version of shmem before this layout")
	return cmd
}

// postUpgradeMigrate runs the new binary's migration once an upgrade has
// installed it, so the first command afterwards does not pay for it. A
// binary without the command is skipped; a failure is reported and left
// to the next open, which does the same work.
var postUpgradeMigrate = func(bin string) {
	out, err := exec.Command(bin, "admin", "migrate", "--help").Output()
	if err != nil || !strings.Contains(string(out), "admin migrate [flags]") {
		return
	}
	c := exec.Command(bin, "admin", "migrate", "--quiet")
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: migrating your memory to the new layout didn't finish (%v); shmem retries when it next opens it.\n", err)
	}
}
