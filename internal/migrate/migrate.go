// Package migrate brings what an older shmem left on disk into the
// databases, at once, and hands it back (revert). Every open does the
// same work lazily; this is the explicit form, for `shmem admin migrate`
// and for a server's sweep over its accounts.
package migrate

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/loginflow"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
	authdb "github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// Names of machine state the CLI keeps (see projects.ReadLocalState):
// which servers the sharing workspace moved to, and which agents have
// connected.
const (
	ShareWorkspaceState = "share-workspace.json"
	AgentsState         = "agents.json"
)

func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

// Accounts returns the data roots of the accounts a server keeps, other
// than root itself, sorted: the directories under <root>/users, every
// root a keys.json entry names, and every root in the sign-in database.
// The server takes an account's root from those as written, so one can
// be anywhere. Empty for a machine's root.
func Accounts(root string) ([]string, error) {
	seen := map[string]bool{filepath.Clean(root): true}
	var roots []string
	add := func(r string) {
		if r == "" {
			return
		}
		if abs, err := filepath.Abs(r); err == nil {
			r = abs
		}
		if r = filepath.Clean(r); !seen[r] {
			seen[r] = true
			roots = append(roots, r)
		}
	}
	if entries, err := os.ReadDir(filepath.Join(root, "users")); err == nil {
		for _, e := range entries {
			if e.IsDir() {
				add(filepath.Join(root, "users", e.Name()))
			}
		}
	}
	keys, err := keysfile.Load(filepath.Join(root, "keys.json"))
	if err != nil {
		return nil, err
	}
	if keys != nil {
		for _, e := range keys.Keys {
			add(e.Root)
		}
	}
	// Opening the sign-in database creates it, so only one that exists.
	if auth := filepath.Join(root, "auth.db"); fileExists(auth) {
		db, err := authdb.Open(auth, filepath.Join(root, "users"))
		if err != nil {
			return nil, err
		}
		all, err := db.All()
		db.Close()
		if err != nil {
			return nil, err
		}
		for _, a := range all {
			add(a.Root)
		}
	}
	sort.Strings(roots)
	return roots, nil
}

func fileExists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && !fi.IsDir()
}

// All runs op (Run or Revert) on the server root and on every account
// of it, going on past an account that fails. It reports one line an
// account that changed or failed, and returns an error naming how many
// failed. Run it for a revert with the server stopped: the server root
// has no store to carry the mark that keeps a running server from
// bringing its files in again.
//
// It refuses to run as anyone but the owner of root: the databases and
// files it creates would belong to that user, and the server could no
// longer open them.
func All(w io.Writer, root string, revert bool) error {
	if err := sameOwner(root); err != nil {
		return err
	}
	op := func(w io.Writer, loc storeloc.Location) error { return Run(w, loc, true) }
	if revert {
		op = Revert
	}
	accounts, err := Accounts(root)
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}
	roots := append([]string{root}, accounts...)
	users := filepath.Join(filepath.Clean(root), "users")
	changed, failed := 0, 0
	for _, r := range roots {
		label := "server root"
		switch {
		case r == root:
		case filepath.Dir(r) == users:
			label = filepath.Base(r)
		default:
			label = r
		}
		var out strings.Builder
		// LocationOf, so SHMEM_DB_PATH applies to this process's own
		// root as it does everywhere else.
		if err := op(&out, projects.LocationOf(r)); err != nil {
			failed++
			fmt.Fprintf(w, "%s: FAILED: %v\n", label, err)
			continue
		}
		var first string
		for _, line := range strings.Split(out.String(), "\n") {
			if strings.HasPrefix(line, "Migrated") || strings.HasPrefix(line, "Reverted") {
				first = line
				break
			}
		}
		if first != "" {
			changed++
			fmt.Fprintf(w, "%s: %s\n", label, first)
		}
	}
	verb := "migrated"
	if revert {
		verb = "reverted"
	}
	count := fmt.Sprintf("%d accounts", len(roots)-1)
	if len(roots) == 2 {
		count = "1 account"
	}
	fmt.Fprintf(w, "%s and the server root checked: %d %s, %d failed.\n", count, changed, verb, failed)
	if failed > 0 {
		return fmt.Errorf("%d of %d failed", failed, len(roots))
	}
	return nil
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
		ShareWorkspaceState, ignoresync.StateName, AgentsState,
		account.AddedRulesState, account.AllowRulesState,
		permissions.GroupsState,
	}
}

// factsElsewhere returns the directory of the fact store SHMEM_DB_PATH
// names, when that is not the account's own database (see
// storeloc.Location.StoreFile), and the schema version it has. The
// account's tables never go there; only its version, and the fact
// store's own state, are this package's business.
func factsElsewhere(loc storeloc.Location) (dir string, version int, ok bool, err error) {
	if !loc.FactsElsewhere() {
		return "", 0, false, nil
	}
	dir = filepath.Join(loc.FactDBPath(), "facts")
	version, ok, err = store.SchemaVersionOf(dir)
	return dir, version, ok, err
}

// Run brings the account at loc up to the layout this version uses,
// reporting what it did to w. quiet prints nothing when there was
// nothing to do.
func Run(w io.Writer, loc storeloc.Location, quiet bool) error {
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

// Revert hands the account at loc back to the version before
// the single-database layout: every imported table goes back to the file
// that version reads, then the database is stamped with that version's
// schema and marked, so this build leaves it alone.
func Revert(w io.Writer, loc storeloc.Location) error {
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
	const again = "run the revert again to finish it, or 'shmem admin migrate' to undo it"
	var did []string
	for _, s := range sideStores(loc) {
		wrote, err := s.revert()
		if err != nil {
			return fmt.Errorf("revert %s: %w (%s)", s.name, err, again)
		}
		if wrote {
			did = append(did, s.name)
		}
	}
	files := 0
	for _, scope := range []accountdb.Scope{accountdb.Account, accountdb.Local} {
		wrote, err := accountdb.RevertState(loc, scope)
		if err != nil {
			return fmt.Errorf("revert settings and state: %w (%s)", err, again)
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
