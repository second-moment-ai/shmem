// Package accountdelete deletes an account from a multi-user server and
// everything the server holds for it: its keys in keys.json, its
// sign-ins in auth.db, its place in groups.json, the grants other
// accounts' projects give to groups it owned, and its data root.
//
// Deletion is two steps. Plan finds what there is to delete without
// changing anything, which is what a dry run prints. Execute carries a
// plan out, revoking access before it touches data: keys, then
// sign-ins, then groups and grants, and the data root last. A failure
// part-way never leaves data gone but access working. Before the first
// step Execute records the plan in <root>/account-deletions-pending.json
// and clears it when every step is done, so a fresh Plan after a run
// that stopped part-way still finds the roots and grants left, though
// the account's keys and sign-ins are gone. Every step is a no-op on
// what is already gone, so running the deletion again finishes it.
//
// A deleted data root is left as an empty directory holding only a
// marker file (TombstoneName), never removed outright, so the server
// never gives its path to a new account: a running server may still
// hold the deleted files open under that path.
//
// What it does not reach: copies of the account's facts that clients
// pulled from its shared projects to their own machines, and facts it
// wrote into projects other accounts own, which belong to those
// projects. Backups age out on the operator's own schedule.
package accountdelete

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/serverauth/accountdb"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// ErrNotFound is returned by Plan for an account the server holds
// nothing for.
var ErrNotFound = errors.New("no such account")

// TombstoneName is the marker file left in a deleted data root.
const TombstoneName = ".shmem-account-deleted"

// PendingName is the file, under the server root, that records the
// deletions started but not finished.
const PendingName = "account-deletions-pending.json"

// Server is a multi-user server's state on disk.
type Server struct {
	// Root is the server root (SHMEM_ROOT): keys.json, auth.db and
	// groups.json live here.
	Root string
	// Accounts is the server's auth.db. Nil means the server has none
	// (keys.json only).
	Accounts *accountdb.DB
}

func (s Server) keysPath() string { return filepath.Join(s.Root, "keys.json") }

// keyAccounts returns the identities of keys.json's keys that are not
// revoked (keysfile.File.Accounts); none when there is no file.
func (s Server) keyAccounts() ([]keysfile.Entry, error) {
	f, err := keysfile.Load(s.keysPath())
	if err != nil || f == nil {
		return nil, err
	}
	return f.Accounts(), nil
}

// activeKeys counts account's keys that are not revoked.
func (s Server) activeKeys(account string) (int, error) {
	entries, err := s.keyAccounts()
	n := 0
	for _, e := range entries {
		if e.User == account {
			n++
		}
	}
	return n, err
}

// keyRoots maps each account holding a key that is not revoked to every
// data root its keys name, sorted; a key with no root names the server
// root.
func (s Server) keyRoots() (map[string][]string, error) {
	entries, err := s.keyAccounts()
	seen := map[string]map[string]bool{}
	for _, e := range entries {
		root := e.Root
		if root == "" {
			root = s.Root
		}
		if seen[e.User] == nil {
			seen[e.User] = map[string]bool{}
		}
		seen[e.User][root] = true
	}
	out := make(map[string][]string, len(seen))
	for user, roots := range seen {
		for r := range roots {
			out[user] = append(out[user], r)
		}
		sort.Strings(out[user])
	}
	return out, err
}

// Plan is what deleting one account would remove.
type Plan struct {
	// Account is the account id (the identity facts and groups name).
	Account string `json:"account"`
	// SignIns are the emails bound to it in auth.db.
	SignIns []string `json:"sign_ins,omitempty"`
	// Keys is how many keys.json keys belong to it.
	Keys int `json:"keys"`
	// Roots are its data roots: everything under each is deleted.
	Roots []Root `json:"roots,omitempty"`
	// Groups is where it appears in groups.json. Owned groups are
	// deleted; it leaves the others.
	Groups permissions.AccountGroups `json:"groups"`
	// Grants are other accounts' projects that grant a group it owns;
	// those grants are removed with the group.
	Grants []Grant `json:"grants,omitempty"`
}

// Root is a data root and how much it holds.
type Root struct {
	Path   string `json:"path"`
	Exists bool   `json:"exists"`
	Files  int    `json:"files"`
	Bytes  int64  `json:"bytes"`
}

// Grant is one project's grants to groups being deleted.
type Grant struct {
	Owner   string   `json:"owner"`
	Project string   `json:"project"`
	Path    string   `json:"path"`
	Groups  []string `json:"groups"`
}

// Empty reports whether the plan deletes nothing.
func (p Plan) Empty() bool {
	return len(p.SignIns) == 0 && p.Keys == 0 && len(p.Roots) == 0 && p.Groups.Empty() && len(p.Grants) == 0
}

// Plan finds what deleting the account named by ref would remove. ref is
// an account id or an email bound to one. It changes nothing.
func (s Server) Plan(ref string) (Plan, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return Plan{}, errors.New("name an account (its id or sign-in email)")
	}
	pending, err := s.loadPending()
	if err != nil {
		return Plan{}, err
	}
	account := ref
	found := false
	if s.Accounts != nil {
		a, ok, err := s.Accounts.Get(ref)
		if err != nil {
			return Plan{}, err
		}
		if ok {
			account, found = a.User, true
		}
	}
	if !found {
		// A deletion that stopped part-way has already removed the
		// sign-in that mapped the email to the account.
		if user, ok := pending.byEmail(ref); ok {
			account = user
		}
	}
	p := Plan{Account: account}
	pend, hasPending := pending.Accounts[account]

	rootSet := map[string]bool{}
	if s.Accounts != nil {
		signIns, err := s.Accounts.ByUser(account)
		if err != nil {
			return Plan{}, err
		}
		for _, a := range signIns {
			p.SignIns = append(p.SignIns, a.Email)
			rootSet[a.Root] = true
		}
	}
	keyRoots, err := s.keyRoots()
	if err != nil {
		return Plan{}, err
	}
	if p.Keys, err = s.activeKeys(account); err != nil {
		return Plan{}, err
	}
	for _, root := range keyRoots[account] {
		rootSet[root] = true
	}
	for _, root := range pend.Roots {
		rootSet[root] = true
	}
	if p.Groups, err = permissions.GroupsOf(s.Root, account); err != nil {
		return Plan{}, err
	}
	if len(p.SignIns) == 0 && p.Keys == 0 && p.Groups.Empty() && !hasPending {
		return Plan{}, fmt.Errorf("%w: %q", ErrNotFound, ref)
	}

	others := s.otherRoots(account, keyRoots)
	for root := range rootSet {
		if err := s.checkRoot(root, others); err != nil {
			return Plan{}, err
		}
		r, err := measure(root)
		if err != nil {
			return Plan{}, err
		}
		p.Roots = append(p.Roots, r)
	}
	sort.Slice(p.Roots, func(i, j int) bool { return p.Roots[i].Path < p.Roots[j].Path })

	// Grants to the groups it owns, and to the ones a run that stopped
	// part-way already deleted.
	owned := union(p.Groups.Owned, pend.Owned)
	owners := make([]string, 0, len(others))
	for owner := range others {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	seen := map[string]bool{}
	for _, owner := range owners {
		for _, root := range others[owner] {
			grants, err := permissions.GrantsTo(root, owned)
			if err != nil {
				return Plan{}, fmt.Errorf("read %s's grants: %w", owner, err)
			}
			projects := make([]string, 0, len(grants))
			for name := range grants {
				projects = append(projects, name)
			}
			sort.Strings(projects)
			for _, name := range projects {
				path := filepath.Join(root, "projects", name)
				if seen[path] {
					continue
				}
				seen[path] = true
				p.Grants = append(p.Grants, Grant{Owner: owner, Project: name, Groups: grants[name], Path: path})
			}
		}
	}
	return p, nil
}

func union(a, b []string) []string {
	set := map[string]bool{}
	var out []string
	for _, list := range [][]string{a, b} {
		for _, v := range list {
			if !set[v] {
				set[v] = true
				out = append(out, v)
			}
		}
	}
	sort.Strings(out)
	return out
}

// otherRoots maps every other account to its data roots.
func (s Server) otherRoots(account string, keyRoots map[string][]string) map[string][]string {
	out := map[string][]string{}
	for user, roots := range keyRoots {
		if user != account {
			out[user] = append(out[user], roots...)
		}
	}
	if s.Accounts != nil {
		for user, root := range s.Accounts.Users() {
			if user != account {
				out[user] = append(out[user], root)
			}
		}
	}
	return out
}

// checkRoot refuses a data root whose deletion would take anything but
// this account's data with it: the server root or a directory above it,
// a relative path, a symbolic link, or a directory another account's
// root is in or under. Paths are compared with symbolic links resolved,
// so two spellings of one directory are the same root.
//
// Another account whose root is the server root itself (a keys.json key
// with no root) holds its data in <server root>/projects, so that is
// what it claims: the accounts under <server root>/users don't overlap
// it.
func (s Server) checkRoot(root string, others map[string][]string) error {
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("refusing to delete data root %q: not an absolute path", root)
	}
	if fi, err := os.Lstat(root); err == nil && fi.Mode()&fs.ModeSymlink != 0 {
		return fmt.Errorf("refusing to delete data root %s: it is a symbolic link; delete what it points to by hand", root)
	}
	server, err := canonical(s.Root)
	if err != nil {
		return err
	}
	croot, err := canonical(root)
	if err != nil {
		return err
	}
	if croot == server || within(server, croot) {
		return fmt.Errorf("refusing to delete data root %s: it holds the server root (%s); an account whose keys name no root of their own can't be deleted this way", root, s.Root)
	}
	users := make([]string, 0, len(others))
	for user := range others {
		users = append(users, user)
	}
	sort.Strings(users)
	for _, user := range users {
		for _, other := range others[user] {
			claim, err := canonical(other)
			if err != nil {
				return err
			}
			if claim == server {
				claim = filepath.Join(server, "projects")
			}
			if claim == croot || within(claim, croot) || within(croot, claim) {
				return fmt.Errorf("refusing to delete data root %s: it overlaps %s's (%s)", root, user, other)
			}
		}
	}
	return nil
}

// canonical makes path absolute and resolves the symbolic links in the
// longest part of it that exists, so every spelling of a directory
// gives the same string.
func canonical(path string) (string, error) {
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve %s: %w", path, err)
	}
	rest := ""
	for dir := abs; ; {
		real, err := filepath.EvalSymlinks(dir)
		if err == nil {
			return filepath.Join(real, rest), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("resolve %s: %w", path, err)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return abs, nil
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
	}
}

// within reports whether path is strictly inside dir.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func measure(root string) (Root, error) {
	r := Root{Path: filepath.Clean(root)}
	if tombstoned(r.Path) {
		return r, nil
	}
	err := filepath.WalkDir(r.Path, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		r.Exists = true
		if d.Type().IsRegular() {
			r.Files++
			if info, err := d.Info(); err == nil {
				r.Bytes += info.Size()
			}
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return Root{Path: r.Path}, nil
	}
	return r, err
}

// Result is what Execute removed.
type Result struct {
	Account      string                    `json:"account"`
	KeysRevoked  int                       `json:"keys_revoked"`
	SignIns      int                       `json:"sign_ins_removed"`
	Groups       permissions.AccountGroups `json:"groups"`
	Grants       []Grant                   `json:"grants_removed,omitempty"`
	RootsDeleted []string                  `json:"roots_deleted,omitempty"`
}

// tombstoned reports whether root is a deleted root: a directory
// holding only the marker file.
func tombstoned(root string) bool {
	entries, err := os.ReadDir(root)
	return err == nil && len(entries) == 1 && entries[0].Name() == TombstoneName
}

// Execute carries out p: keys, sign-ins, groups and grants, then the
// data roots. It stops at the first failure and returns what it had
// done; Plan and Execute again finish the deletion.
//
// p must be fresh. Once its sign-ins are gone, the same email signing in
// again is a new account; a plan kept and executed after that could
// reach the new account's groups. The roots are safe either way: a
// deleted root is never given out again, and a root another account
// claims by the time Execute runs is refused.
func (s Server) Execute(p Plan) (Result, error) {
	res := Result{Account: p.Account}
	if p.Account == "" {
		return res, errors.New("execute: plan names no account")
	}
	keys, err := s.activeKeys(p.Account)
	if err != nil {
		return res, err
	}
	if keys > 0 {
		if err := keysReplaceable(s.keysPath()); err != nil {
			return res, err
		}
	}
	if err := s.recordPending(p); err != nil {
		return res, err
	}
	if res.KeysRevoked, err = keysfile.RevokeUser(s.keysPath(), p.Account, time.Now()); err != nil {
		return res, fmt.Errorf("revoke keys: %w", err)
	}
	if s.Accounts != nil {
		if res.SignIns, err = s.Accounts.DeleteUser(p.Account); err != nil {
			return res, fmt.Errorf("remove sign-ins: %w", err)
		}
	}
	if res.Groups, err = permissions.ForgetAccount(s.Root, p.Account); err != nil {
		return res, fmt.Errorf("remove from groups: %w", err)
	}
	owned := union(p.Groups.Owned, res.Groups.Owned)
	for _, g := range p.Grants {
		if _, err := os.Stat(g.Path); errors.Is(err, fs.ErrNotExist) {
			continue // the project was deleted since the plan
		}
		dropped, err := permissions.DropGrants(g.Path, union(owned, g.Groups))
		if err != nil {
			return res, fmt.Errorf("remove grants on %s/%s: %w", g.Owner, g.Project, err)
		}
		if len(dropped) > 0 {
			res.Grants = append(res.Grants, Grant{Owner: g.Owner, Project: g.Project, Path: g.Path, Groups: dropped})
		}
	}
	// Every sign-in and key of the account is gone by now, so any
	// account still naming a root here is someone else's.
	keyRoots, err := s.keyRoots()
	if err != nil {
		return res, err
	}
	claims := s.otherRoots("", keyRoots)
	for _, r := range p.Roots {
		if err := s.checkRoot(r.Path, claims); err != nil {
			return res, err
		}
		deleted, err := deleteRoot(r.Path)
		if err != nil {
			return res, fmt.Errorf("delete data root %s: %w", r.Path, err)
		}
		if deleted {
			res.RootsDeleted = append(res.RootsDeleted, r.Path)
		}
	}
	if err := s.clearPending(p.Account); err != nil {
		return res, err
	}
	return res, nil
}

// deleteRoot deletes everything in root and leaves the directory with
// only the marker file in it. deleted is false when there was nothing
// to delete.
func deleteRoot(root string) (deleted bool, err error) {
	if _, err := os.Lstat(root); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if tombstoned(root) {
		return false, nil
	}
	if err := os.RemoveAll(root); err != nil {
		return false, err
	}
	if err := os.Mkdir(root, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return true, fmt.Errorf("keep the deleted root's path: %w", err)
	}
	note := []byte("This account was deleted " + time.Now().UTC().Format(time.RFC3339) + ".\n" +
		"The directory is kept, empty, so its path is never given to another account.\n")
	if err := os.WriteFile(filepath.Join(root, TombstoneName), note, 0o600); err != nil {
		return true, fmt.Errorf("keep the deleted root's path: %w", err)
	}
	return true, nil
}
