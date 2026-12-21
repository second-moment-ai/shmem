package servermain

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

const accountsUsage = `usage:
  shmem-mcp accounts                          list accounts and how each signs in
  shmem-mcp accounts bind <email> <account>   make <email>'s sign-in use an existing keys.json account
  shmem-mcp accounts delete <account|email> [--dry-run | --yes]
                                              delete an account and all its data (lists it first;
                                              nothing is deleted without --yes)

An existing keys.json account keeps its id and data root when its owner
starts signing in. If the id is the owner's email, that happens on its
own at first sign-in; otherwise bind the email to it first, or the
first sign-in gets a new, empty account.`

// runAccounts is the accounts subcommand, an operator's view of
// auth.db under root: which accounts exist, and binding a sign-in
// email to an existing keys.json account before its owner first signs
// in.
func runAccounts(w io.Writer, root string, args []string) error {
	args = withoutRootFlag(args) // already applied as root (applyOperatorRoot)
	switch {
	case len(args) == 0:
		return listAccounts(w, root)
	case args[0] == "bind" && len(args) == 3:
		return bindAccount(w, root, args[1], args[2])
	case args[0] == "delete":
		return deleteAccount(w, root, args[1:])
	default:
		return errors.New(accountsUsage)
	}
}

func openAccounts(root string) (*accountdb.DB, error) {
	// Run as anyone else (root, over a remote shell), this would create
	// or tighten auth.db as that user, and the server could no longer
	// open it.
	if err := sameOwner(root); err != nil {
		return nil, err
	}
	return accountdb.Open(filepath.Join(root, "auth.db"), filepath.Join(root, "users"))
}

// keysAccount is a keys.json account: its data root, and whether the
// entry names it. An entry without a root serves the server root itself
// (a single-tenant server), so that is its root here too; sign-in never
// adopts such an entry, which takes an explicit root.
type keysAccount struct {
	root     string
	explicit bool
}

func keysAccounts(root string) (map[string]keysAccount, error) {
	f, err := keysfile.Load(filepath.Join(root, "keys.json"))
	if err != nil {
		return nil, err
	}
	out := map[string]keysAccount{}
	if f == nil {
		return out, nil
	}
	for _, e := range f.Accounts() {
		if e.User == "" {
			continue
		}
		a := keysAccount{root: e.Root, explicit: e.Root != ""}
		if !a.explicit {
			a.root = root
		}
		out[e.User] = a
	}
	return out, nil
}

func bindAccount(w io.Writer, root, email, user string) error {
	keys, err := keysAccounts(root)
	if err != nil {
		return err
	}
	acct, ok := keys[user]
	dataRoot := acct.root
	if !ok {
		return fmt.Errorf("%q is not an account in %s", user, filepath.Join(root, "keys.json"))
	}
	db, err := openAccounts(root)
	if err != nil {
		return err
	}
	defer db.Close()
	a, err := db.Bind(email, user, dataRoot)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "Bound %s to account %s (%s). Its first sign-in uses that account and its memory.\n", a.Email, a.User, a.Root)
	return nil
}

func listAccounts(w io.Writer, root string) error {
	keys, err := keysAccounts(root)
	if err != nil {
		return err
	}
	db, err := openAccounts(root)
	if err != nil {
		return err
	}
	defer db.Close()
	signIns, err := db.All()
	if err != nil {
		return err
	}

	bound := map[string]string{} // account id → sign-in email
	for _, a := range signIns {
		bound[a.User] = a.Email
	}
	folded := map[string]int{} // how many keys.json ids share a folded form
	for id := range keys {
		folded[accountdb.NormalizeEmail(id)]++
	}

	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ACCOUNT\tSIGN-IN\tROOT")
	ids := make([]string, 0, len(keys))
	for id := range keys {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	// The SIGN-IN column is about sign-in only. A keys.json account's
	// keys work whatever it says, so a bind hint is phrased as a step
	// to take before sign-in, not as a fault (a key-only server shows
	// one on every row).
	unbound := false
	for _, id := range ids {
		var state string
		switch {
		case bound[id] != "":
			state = bound[id]
		case folded[accountdb.NormalizeEmail(id)] > 1:
			state = "bind before sign-in (ids differ only in case)"
		case !keys[id].explicit:
			state = "bind before sign-in (no root in keys.json)"
		case strings.Contains(id, "@"):
			state = "on first sign-in as " + accountdb.NormalizeEmail(id)
		default:
			state = "bind before sign-in (id isn't an email)"
		}
		if strings.HasPrefix(state, "bind before") {
			unbound = true
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\n", id, state, keys[id].root)
	}
	for _, a := range signIns {
		if _, inKeys := keys[a.User]; !inKeys {
			fmt.Fprintf(tw, "%s\t%s\t%s\n", a.User, a.Email, a.Root)
		}
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if unbound {
		fmt.Fprintln(w, "\nkeys.json keys work as they are. \"bind before sign-in\" matters only if you turn on\nsign-in (SHMEM_OAUTH_ISSUER): see `shmem-mcp accounts bind`.")
	}
	return nil
}

// shmemRoot is the server root: SHMEM_ROOT, else ~/.shmem.
func shmemRoot() string {
	if r := os.Getenv("SHMEM_ROOT"); r != "" {
		return r
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".shmem")
	}
	return ""
}
