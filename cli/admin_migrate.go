package cli

import (
	"fmt"
	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

func newMigrateCmd() *cobra.Command {
	var quiet, revert bool
	cmd := &cobra.Command{
		Use:   "migrate",
		Short: "Bring this machine's memory up to the layout this version uses, now",
		Long: `Brings what an older version of shmem left on disk into the database:
the share log and staged nominations become tables of it, and so do your
share rules, project list, grants and other settings. What belongs to this
machine alone (the queue of unsent writes, sync state, groups) goes to local.db
in your shmem directory. Your .env and .shmemignore files stay files.

You don't need to run this. Every shmem command does the same when it
first opens your memory; 'shmem upgrade' runs it so the first command
after an upgrade doesn't have to. The files this replaces are kept in the
legacy directory of your shmem directory.

Once migrated, older versions of shmem refuse to open your memory.
--revert undoes it: it writes those tables back to the files older
versions read and hands the database back to them. Install the older
version afterwards; until you do, this version refuses the database
rather than migrate it again. Running 'shmem admin migrate' without the
flag, or upgrading to a newer version, brings it back.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if revert {
				return runMigrateRevert(cmd.OutOrStdout(), projects.ActiveLocation())
			}
			return runMigrate(cmd.OutOrStdout(), projects.ActiveLocation(), quiet)
		},
	}
	cmd.Flags().BoolVar(&quiet, "quiet", false, "Print nothing when there is nothing to do")
	cmd.Flags().BoolVar(&revert, "revert", false, "Hand your memory back to the version of shmem before this layout")
	return cmd
}

// sideStore is a store an older version kept in a file of its own.
type sideStore struct {
	name, legacy string
	open         func() error
	revert       func() (bool, error)
}

func sideStores(loc storeloc.Location) []sideStore {
	return []sideStore{
		{"the share log", loc.LedgerPath(), func() error {
			l, err := shares.OpenAt(loc)
			if err == nil {
				l.Close()
			}
			return err
		}, func() (bool, error) { return shares.Revert(loc) }},
		{"staged nominations", loc.StagingPath(), func() error {
			d, err := staging.OpenAt(loc)
			if err == nil {
				d.Close()
			}
			return err
		}, func() (bool, error) { return staging.Revert(loc) }},
		{"the queue of unsent writes", filepath.Join(loc.QueueDir(), "queue.db"), func() error {
			q, err := pending.OpenAt(loc)
			if err == nil {
				q.Close()
			}
			return err
		}, func() (bool, error) { return pending.Revert(loc) }},
	}
}

// accountStateNames and localStateNames are the small files older
// versions kept in the shmem root, now rows of the account database and
// of local.db (see accountdb.ReadState). Each is brought in when it is
// first read; migrate brings them all in at once.
func accountStateNames(loc storeloc.Location) []string {
	names := append([]string{}, staging.StateNames...)
	names = append(names, projects.RegistryState, projects.LocalOnlyState, accountdb.StoreMetaState)
	// Each project's grants.
	grants, _ := filepath.Glob(filepath.Join(loc.Root, "projects", "*", ".permissions.json"))
	for _, path := range grants {
		names = append(names, "projects/"+filepath.Base(filepath.Dir(path))+"/.permissions.json")
	}
	return names
}

func localStateNames() []string {
	return []string{
		".sync/state.json", ".sync/history.json", loginflow.PendingChoiceState,
		shareclient.InboxState, shareclient.AccountState,
		shareMoveStateName, ignoresync.StateName, agentsSeenStateName,
		account.AddedRulesState, account.AllowRulesState,
		permissions.GroupsState,
	}
}

// factsElsewhere returns the directory of the fact store SHMEM_DB_PATH
// names, when that is not the account's own database (see
// storeloc.Location.StoreFile), and the schema version it has. The
// account's tables never go there; only its version is this command's
// business.
func factsElsewhere(loc storeloc.Location) (dir string, version int, ok bool, err error) {
	if !loc.FactsElsewhere() {
		return "", 0, false, nil
	}
	dir = filepath.Join(loc.FactDBPath(), "facts")
	version, ok, err = store.SchemaVersionOf(dir)
	return dir, version, ok, err
}

func runMigrate(w io.Writer, loc storeloc.Location, quiet bool) error {
	if dir, v, ok, err := factsElsewhere(loc); err != nil {
		return err
	} else if ok && v <= store.CurrentSchemaVersion {
		if err := store.ClearReverted(dir); err != nil {
			return err
		}
		st, err := store.Open(dir)
		if err != nil {
			return err
		}
		st.Close()
		if v < store.CurrentSchemaVersion {
			fmt.Fprintf(w, "Migrated: brought the database at %s up to date.\n", tildePath(dir))
		}
	}
	dir := filepath.Dir(loc.StoreFile())
	before, ok, err := store.SchemaVersionOf(dir)
	if err != nil {
		return err
	}
	if !ok {
		// A root with no memory of its own, such as a server's, which
		// holds every account's groups: only its machine state moves.
		in, err := accountdb.ImportState(loc, accountdb.Local, localStateNames()...)
		if err != nil {
			return fmt.Errorf("migrate settings and state: %w", err)
		}
		switch {
		case len(in) > 0:
			fmt.Fprintf(w, "Migrated: imported %s. No memory store at %s.\n", stateFiles(len(in)), tildePath(loc.StoreFile()))
		case !quiet:
			fmt.Fprintf(w, "No memory store at %s yet; nothing to migrate.\n", tildePath(loc.StoreFile()))
		}
		return nil
	}

	// Asking for the migration is what lifts a revert.
	if err := store.ClearReverted(dir); err != nil {
		return err
	}
	var did []string
	st, err := store.Open(dir)
	if err != nil {
		return err
	}
	st.Close()
	if before < store.CurrentSchemaVersion {
		did = append(did, "brought the database up to date")
	}

	// Opening each store brings in the file an older version kept for it.
	for _, s := range sideStores(loc) {
		if !isLegacyData(s.legacy) {
			continue
		}
		if err := s.open(); err != nil {
			return fmt.Errorf("migrate %s: %w", s.name, err)
		}
		if !isLegacyData(s.legacy) {
			did = append(did, "imported "+s.name)
		}
	}

	var files []string
	for _, scope := range []struct {
		scope accountdb.Scope
		names []string
	}{{accountdb.Account, accountStateNames(loc)}, {accountdb.Local, localStateNames()}} {
		in, err := accountdb.ImportState(loc, scope.scope, scope.names...)
		if err != nil {
			return fmt.Errorf("migrate settings and state: %w", err)
		}
		files = append(files, in...)
	}
	if len(files) > 0 {
		did = append(did, "imported "+stateFiles(len(files)))
	}

	if len(did) == 0 {
		if !quiet {
			fmt.Fprintln(w, "Already up to date; nothing to migrate.")
		}
		return nil
	}
	fmt.Fprintf(w, "Migrated: %s.\n", strings.Join(did, "; "))
	if len(did) > 1 || before >= store.CurrentSchemaVersion {
		fmt.Fprintf(w, "The files this replaced are in %s.\n", tildePath(filepath.Join(loc.Root, "legacy")))
	}
	return nil
}

// runMigrateRevert hands the account at loc back to the version before
// the single-database layout: every imported table goes back to the file
// that version reads, then the database is stamped with that version's
// schema and marked, so this build leaves it alone.
func runMigrateRevert(w io.Writer, loc storeloc.Location) error {
	if dir, v, ok, err := factsElsewhere(loc); err != nil {
		return err
	} else if ok && v == store.CurrentSchemaVersion {
		if err := store.MarkReverted(dir); err != nil {
			return fmt.Errorf("revert the database at %s: %w", tildePath(dir), err)
		}
		fmt.Fprintf(w, "Reverted: handed the database at %s back to the older version.\n", tildePath(dir))
	}
	dir := filepath.Dir(loc.StoreFile())
	v, ok, err := store.SchemaVersionOf(dir)
	if err != nil {
		return err
	}
	if !ok {
		// A root with no memory of its own (see runMigrate). Nothing
		// here can carry the mark that stops this build bringing the
		// files in again, so revert it with nothing running on it.
		wrote, err := accountdb.RevertState(loc, accountdb.Local)
		if err != nil {
			return fmt.Errorf("revert settings and state: %w", err)
		}
		if len(wrote) == 0 {
			fmt.Fprintf(w, "No memory store at %s; nothing to revert.\n", tildePath(loc.StoreFile()))
			return nil
		}
		if err := accountdb.RemoveLocal(loc.Root); err != nil {
			return err
		}
		fmt.Fprintf(w, "Reverted: wrote %s back where older versions read them.\n", stateFiles(len(wrote)))
		fmt.Fprintln(w, "This directory has no memory store to mark, so this version brings them in again the next time it runs here.")
		return nil
	}
	if v > store.CurrentSchemaVersion {
		return fmt.Errorf("the database at %s was written by a newer version of shmem (schema v%d); revert it with that version", tildePath(loc.StoreFile()), v)
	}
	// A mark on a store that still has the current version is a revert
	// that stopped part-way; this run finishes it.
	if already, err := store.Reverted(dir); err != nil {
		return err
	} else if already && v < store.CurrentSchemaVersion {
		fmt.Fprintln(w, "This memory store is already reverted; nothing to revert.")
		fmt.Fprintln(w, "Install the older version of shmem, or run 'shmem admin migrate' to come back to this one.")
		return nil
	}
	// Mark first: a hook or an MCP server that opens a side store while
	// the tables go back to files is refused, where it would otherwise
	// bring a file just written back in again.
	if v == store.CurrentSchemaVersion {
		if err := store.BeginRevert(dir); err != nil {
			return err
		}
	}
	var did []string
	for _, s := range sideStores(loc) {
		wrote, err := s.revert()
		if err != nil {
			return fmt.Errorf("revert %s: %w (run 'shmem admin migrate --revert' again to finish, or 'shmem admin migrate' to undo it)", s.name, err)
		}
		if wrote {
			did = append(did, s.name)
		}
	}
	files := 0
	for _, scope := range []accountdb.Scope{accountdb.Account, accountdb.Local} {
		wrote, err := accountdb.RevertState(loc, scope)
		if err != nil {
			return fmt.Errorf("revert settings and state: %w", err)
		}
		files += len(wrote)
	}
	if files > 0 {
		did = append(did, stateFiles(files))
	}
	// Everything local.db held has gone back to files.
	if err := accountdb.RemoveLocal(loc.Root); err != nil {
		return err
	}
	if v < store.CurrentSchemaVersion && len(did) == 0 {
		fmt.Fprintln(w, "This memory store is already in the older layout; nothing to revert.")
		return nil
	}
	if err := store.MarkReverted(dir); err != nil {
		return err
	}
	if len(did) > 0 {
		fmt.Fprintf(w, "Reverted: wrote %s back to the files older versions read.\n", joinAnd(did))
	} else {
		fmt.Fprintln(w, "Reverted.")
	}
	fmt.Fprintln(w, "The database is handed back to the older version of shmem. Install it now:")
	fmt.Fprintln(w, "until you do, this version refuses the database rather than migrate it again.")
	fmt.Fprintln(w, "To come back to this version instead, run 'shmem admin migrate'.")
	return nil
}

func stateFiles(n int) string {
	if n == 1 {
		return "1 settings or state file"
	}
	return fmt.Sprintf("%d settings and state files", n)
}

func joinAnd(items []string) string {
	switch len(items) {
	case 0:
		return ""
	case 1:
		return items[0]
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// isLegacyData reports whether path is a side database an older version
// wrote and this one has not imported: present, and not the tombstone an
// import leaves (a few kilobytes, stamped newer than any version reads).
func isLegacyData(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	return !store.IsTombstone(path)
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
