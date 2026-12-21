package permissions

import (
	"os"
	"path/filepath"
	"sort"
)

// AccountGroups is where an account appears in groups.json: the groups
// it owns, the ones it is a member of, and the ones it is invited to.
type AccountGroups struct {
	Owned, Member, Pending []string
}

// Empty reports whether the account appears in no group.
func (a AccountGroups) Empty() bool {
	return len(a.Owned) == 0 && len(a.Member) == 0 && len(a.Pending) == 0
}

// GroupsOf lists where user appears in groups.json, each list sorted.
func GroupsOf(shmemRoot, user string) (AccountGroups, error) {
	owned, member, pending, err := ListGroupsForUser(shmemRoot, user)
	sort.Strings(owned)
	sort.Strings(member)
	sort.Strings(pending)
	return AccountGroups{Owned: owned, Member: member, Pending: pending}, err
}

// ForgetAccount removes user from groups.json, for an account being
// deleted: the groups it owns are deleted, and it leaves the member
// and pending lists of every other group. It returns what it changed.
// An account that appears nowhere changes nothing, so a second call
// is a no-op.
func ForgetAccount(shmemRoot, user string) (AccountGroups, error) {
	var out AccountGroups
	err := withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		changed := false
		for name, g := range gf.Groups {
			switch {
			case g.Owner == user:
				delete(gf.Groups, name)
				out.Owned = append(out.Owned, name)
				changed = true
				continue
			case sliceContains(g.Members, user):
				g.Members = sliceRemove(g.Members, user)
				out.Member = append(out.Member, name)
				changed = true
			}
			if sliceContains(g.Pending, user) {
				g.Pending = sliceRemove(g.Pending, user)
				out.Pending = append(out.Pending, name)
				changed = true
			}
		}
		if !changed {
			return nil
		}
		return saveGroups(path, gf)
	})
	sort.Strings(out.Owned)
	sort.Strings(out.Member)
	sort.Strings(out.Pending)
	return out, err
}

// GrantsTo lists the projects under an account root
// (<root>/projects/<name>) that grant any of groups, by project name,
// with the groups each grants. A project without .permissions.json
// grants nothing.
func GrantsTo(accountRoot string, groups []string) (map[string][]string, error) {
	out := map[string][]string{}
	if len(groups) == 0 {
		return out, nil
	}
	want := make(map[string]bool, len(groups))
	for _, g := range groups {
		want[g] = true
	}
	entries, err := os.ReadDir(filepath.Join(accountRoot, "projects"))
	if os.IsNotExist(err) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		pp, err := LoadProjectPermissions(filepath.Join(accountRoot, "projects", e.Name()))
		if err != nil {
			return nil, err
		}
		if pp == nil {
			continue
		}
		for _, g := range pp.Grants {
			if want[g.Group] {
				out[e.Name()] = append(out[e.Name()], g.Group)
			}
		}
	}
	return out, nil
}

// DropGrants removes every grant to one of groups from the project at
// projectPath, under the project's lock, and returns the groups it
// removed. Grants to other groups are kept.
func DropGrants(projectPath string, groups []string) ([]string, error) {
	want := make(map[string]bool, len(groups))
	for _, g := range groups {
		want[g] = true
	}
	var dropped []string
	err := withProjectPermsLock(projectPath, func() error {
		pp, err := LoadProjectPermissions(projectPath)
		if err != nil || pp == nil {
			return err
		}
		kept := pp.Grants[:0]
		for _, g := range pp.Grants {
			if want[g.Group] {
				dropped = append(dropped, g.Group)
				continue
			}
			kept = append(kept, g)
		}
		if len(dropped) == 0 {
			return nil
		}
		pp.Grants = kept
		return SaveProjectPermissions(projectPath, pp)
	})
	return dropped, err
}
