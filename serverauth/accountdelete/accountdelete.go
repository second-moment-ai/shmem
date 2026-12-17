// Package accountdelete deletes an account from a multi-user server and
// everything the server holds for it: its keys in keys.json, its
// sign-ins in auth.db, its place in groups.json, the grants other
// accounts' projects give to groups it owned, and its data root.
//
// Deletion is two steps. Plan finds what there is to delete without
// changing anything, which is what a dry run prints. Execute carries a
// plan out, revoking access before it touches data: keys, then
// sign-ins, then groups and grants, and the data root last. A failure
// part-way never leaves data gone but access working. Every step is a
// no-op on what is already gone, so executing the same plan again
// finishes one that stopped part-way.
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

// keyRoots maps each account holding a key that is not revoked to its
// data root ("" for the server root).
func (s Server) keyRoots() (map[string]string, error) {
	entries, err := s.keyAccounts()
	out := map[string]string{}
	for _, e := range entries {
		if r, ok := out[e.User]; !ok || r == "" {
			out[e.User] = e.Root
		}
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
	account := ref
	if s.Accounts != nil {
		a, ok, err := s.Accounts.Get(ref)
		if err != nil {
			return Plan{}, err
		}
		if ok {
			account = a.User
		}
	}
	p := Plan{Account: account}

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
	if p.Keys > 0 {
		root := keyRoots[account]
		if root == "" {
			// A key with no root serves the server root itself.
			root = s.Root
		}
		rootSet[root] = true
	}
	if p.Groups, err = permissions.GroupsOf(s.Root, account); err != nil {
		return Plan{}, err
	}
	if len(p.SignIns) == 0 && p.Keys == 0 && p.Groups.Empty() {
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

	owners := make([]string, 0, len(others))
	for owner := range others {
		owners = append(owners, owner)
	}
	sort.Strings(owners)
	for _, owner := range owners {
		grants, err := permissions.GrantsTo(others[owner], p.Groups.Owned)
		if err != nil {
			return Plan{}, fmt.Errorf("read %s's grants: %w", owner, err)
		}
		projects := make([]string, 0, len(grants))
		for name := range grants {
			projects = append(projects, name)
		}
		sort.Strings(projects)
		for _, name := range projects {
			p.Grants = append(p.Grants, Grant{
				Owner: owner, Project: name, Groups: grants[name],
				Path: filepath.Join(others[owner], "projects", name),
			})
		}
	}
	return p, nil
}

// otherRoots maps every other account to its data root.
func (s Server) otherRoots(account string, keyRoots map[string]string) map[string]string {
	out := map[string]string{}
	for user, root := range keyRoots {
		if user == account {
			continue
		}
		if root == "" {
			root = s.Root
		}
		out[user] = root
	}
	if s.Accounts != nil {
		for user, root := range s.Accounts.Users() {
			if user != account {
				out[user] = root
			}
		}
	}
	return out
}

// checkRoot refuses a data root whose deletion would take anything but
// this account's data with it: the server root or a directory above it,
// a relative path, or a directory another account's root is in or under.
func (s Server) checkRoot(root string, others map[string]string) error {
	if root == "" || !filepath.IsAbs(root) {
		return fmt.Errorf("refusing to delete data root %q: not an absolute path", root)
	}
	root = filepath.Clean(root)
	server := filepath.Clean(s.Root)
	if root == server || within(server, root) {
		return fmt.Errorf("refusing to delete data root %s: it holds the server root (%s); an account whose keys name no root of their own can't be deleted this way", root, server)
	}
	for user, other := range others {
		other = filepath.Clean(other)
		if other == root || within(other, root) || within(root, other) {
			return fmt.Errorf("refusing to delete data root %s: it overlaps %s's (%s)", root, user, other)
		}
	}
	return nil
}

// within reports whether path is strictly inside dir.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func measure(root string) (Root, error) {
	r := Root{Path: filepath.Clean(root)}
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

// Execute carries out p: keys, sign-ins, groups and grants, then the
// data roots. It stops at the first failure and returns what it had
// done; executing p again at once picks up where it stopped.
//
// p must be fresh. Once its sign-ins are gone, the same email signing in
// again is a new account, which may be given the same root path; a plan
// kept and executed after that would delete the new account. Plan again
// instead, and keep a root a failed run left behind (Result and the
// error name it) to delete by hand once nothing claims it.
func (s Server) Execute(p Plan) (Result, error) {
	res := Result{Account: p.Account}
	if p.Account == "" {
		return res, errors.New("execute: plan names no account")
	}
	var err error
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
	// The plan's owned groups, too: a run that stopped after deleting
	// them still has their grants to remove.
	owned := append(append([]string{}, p.Groups.Owned...), res.Groups.Owned...)
	for _, g := range p.Grants {
		if _, err := os.Stat(g.Path); errors.Is(err, fs.ErrNotExist) {
			continue // the project was deleted since the plan
		}
		dropped, err := permissions.DropGrants(g.Path, owned)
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
		if _, err := os.Lstat(r.Path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err := os.RemoveAll(r.Path); err != nil {
			return res, fmt.Errorf("delete data root %s: %w", r.Path, err)
		}
		res.RootsDeleted = append(res.RootsDeleted, r.Path)
	}
	return res, nil
}
