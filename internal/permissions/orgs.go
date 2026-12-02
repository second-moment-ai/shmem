package permissions

import (
	"fmt"
	"sort"
	"strings"
	"sync/atomic"
)

// Organizations and groups. A server's accounts each belong to one
// organization (internal/orgs), and a group belongs to its owner's: an
// account's, or the organization itself when the organization owns the
// group ("<slug>/<name>", managed by its admins). Every member of a
// group is in the group's organization. That is the whole sharing
// boundary, since a project is only ever shared with groups: it is
// checked when someone is invited and again when they accept, and an
// account that changes organization leaves its groups first.
//
// This package learns about organizations through OrgResolver, so it
// does not depend on how they are stored. With none set (the CLI
// working on a local groups.json) there are no organizations and no
// boundary.

// OrgResolver answers what group checks need to know about
// organizations.
type OrgResolver interface {
	// OrgOf returns the organization account belongs to and whether it
	// is an admin there.
	OrgOf(account string) (slug string, admin bool)
	// IsOrg reports whether name is an organization's slug.
	IsOrg(name string) bool
	// Admins lists an organization's admins.
	Admins(slug string) []string
}

var orgResolver atomic.Pointer[OrgResolver]

// SetOrgs sets how group checks learn about organizations. Nil turns
// them off.
func SetOrgs(r OrgResolver) {
	if r == nil {
		orgResolver.Store(nil)
		return
	}
	orgResolver.Store(&r)
}

func orgs() OrgResolver {
	if p := orgResolver.Load(); p != nil {
		return *p
	}
	return nil
}

// AdminsGroupName is the local name of an organization's built-in
// admins group, "<slug>/admins". Its members are the organization's
// admins, computed, so it is never stored in groups.json.
const AdminsGroupName = "admins"

type role int

const (
	roleNone role = iota
	roleMember
	roleAdmin
)

// orgRole is user's role in the organization slug.
func orgRole(user, slug string) role {
	r := orgs()
	if r == nil || user == "" {
		return roleNone
	}
	in, admin := r.OrgOf(user)
	switch {
	case in != slug:
		return roleNone
	case admin:
		return roleAdmin
	}
	return roleMember
}

// adminsGroupOf reports whether fullName is an organization's admins
// group, and whose.
func adminsGroupOf(fullName string) (slug string, ok bool) {
	r := orgs()
	if r == nil {
		return "", false
	}
	owner, name, found := strings.Cut(fullName, "/")
	if !found || name != AdminsGroupName || !r.IsOrg(owner) {
		return "", false
	}
	return owner, true
}

// adminsGroupMembers returns the members of an admins group, to a
// caller in that organization.
func adminsGroupMembers(caller, fullName string) ([]string, bool) {
	slug, ok := adminsGroupOf(fullName)
	if !ok || orgRole(caller, slug) == roleNone {
		return nil, false
	}
	admins := append([]string(nil), orgs().Admins(slug)...)
	sort.Strings(admins)
	return admins, true
}

// GroupOrg returns the organization a group belongs to: its owner when
// an organization owns it, else its owner's. Empty with no resolver.
func GroupOrg(owner string) string {
	r := orgs()
	if r == nil {
		return ""
	}
	if r.IsOrg(owner) {
		return owner
	}
	slug, _ := r.OrgOf(owner)
	return slug
}

// canManage reports whether caller may invite to, remove from and
// delete g: its owner, or an admin of the organization that owns it.
func canManage(g *Group, caller string) bool {
	if g.Owner == caller {
		return true
	}
	r := orgs()
	return r != nil && r.IsOrg(g.Owner) && orgRole(caller, g.Owner) == roleAdmin
}

// sameOrg refuses putting user in g when user is in another
// organization.
func sameOrg(g *Group, fullName, user string) error {
	r := orgs()
	if r == nil {
		return nil
	}
	want := GroupOrg(g.Owner)
	if got, _ := r.OrgOf(user); got != want {
		return fmt.Errorf("%w: %s is in organization %q, and group %s belongs to %q", ErrCrossOrg, user, got, fullName, want)
	}
	return nil
}

// CreateOrgGroup creates a group owned by the organization slug, by one
// of its admins, who becomes its first member.
func CreateOrgGroup(shmemRoot, callerUser, slug, localName string) error {
	if orgRole(callerUser, slug) != roleAdmin {
		return fmt.Errorf("%w: only an admin of %q can create its groups", ErrPermissionDenied, slug)
	}
	fullName := slug + "/" + localName
	if _, _, err := ValidateGroupName(fullName); err != nil {
		return err
	}
	if localName == AdminsGroupName {
		return fmt.Errorf("%w: %q is the organization's built-in admins group", ErrGroupExists, fullName)
	}
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		if _, exists := gf.Groups[fullName]; exists {
			return fmt.Errorf("%w: %q", ErrGroupExists, fullName)
		}
		gf.Groups[fullName] = &Group{Owner: slug, Members: []string{callerUser}}
		return saveGroups(path, gf)
	})
}

// RemoveFromGroup takes target out of a group, member or invitee, by
// someone who manages the group. A group's owner stays in it.
func RemoveFromGroup(shmemRoot, callerUser, fullName, target string) error {
	given := fullName
	fullName = OwnGroup(callerUser, fullName)
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		g, exists := gf.Groups[fullName]
		if !exists {
			return groupNotFound(given, fullName)
		}
		if !canManage(g, callerUser) {
			return ErrNotGroupOwner
		}
		if target == g.Owner {
			return fmt.Errorf("%s owns %s and cannot be removed from it; delete the group instead", target, fullName)
		}
		if !sliceContains(g.Members, target) && !sliceContains(g.Pending, target) {
			return fmt.Errorf("%w: %s", ErrUserNotInGroup, target)
		}
		g.Members = sliceRemove(g.Members, target)
		g.Pending = sliceRemove(g.Pending, target)
		return saveGroups(path, gf)
	})
}

// LeaveGroup takes the caller out of a group they belong to or were
// invited to. An owner deletes their group instead of leaving it.
func LeaveGroup(shmemRoot, callerUser, fullName string) error {
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		g, exists := gf.Groups[fullName]
		if !exists {
			return groupNotFound(fullName, fullName)
		}
		if g.Owner == callerUser {
			return fmt.Errorf("you own %s; delete it instead of leaving it", fullName)
		}
		if !sliceContains(g.Members, callerUser) && !sliceContains(g.Pending, callerUser) {
			return ErrUserNotInGroup
		}
		g.Members = sliceRemove(g.Members, callerUser)
		g.Pending = sliceRemove(g.Pending, callerUser)
		return saveGroups(path, gf)
	})
}

// GroupsHolding lists what ties account to the people in its
// organization: the groups of others it belongs to, and the groups it
// owns that hold anyone else, member or invitee. An account changes
// organization only once this is empty, or StripAccount empties it.
func GroupsHolding(shmemRoot, account string) (memberOf, ownedShared []string, err error) {
	gf, err := loadGroups(groupsPath(shmemRoot))
	if err != nil {
		return nil, nil, err
	}
	for name, g := range gf.Groups {
		switch {
		case g.Owner == account:
			if len(sliceRemove(g.Members, account)) > 0 || len(g.Pending) > 0 {
				ownedShared = append(ownedShared, name)
			}
		case sliceContains(g.Members, account):
			memberOf = append(memberOf, name)
		}
	}
	sort.Strings(memberOf)
	sort.Strings(ownedShared)
	return memberOf, ownedShared, nil
}

// StripAccount cuts every group tie account has, for an account an
// admin removed from its organization: it leaves the groups it belongs
// to or was invited to, and the groups it owns lose everyone else. It
// returns the groups it changed.
func StripAccount(shmemRoot, account string) (changed []string, err error) {
	err = withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		for name, g := range gf.Groups {
			if g.Owner == account {
				if len(g.Members) > 1 || len(g.Pending) > 0 {
					g.Members, g.Pending = []string{account}, nil
					changed = append(changed, name)
				}
				continue
			}
			if sliceContains(g.Members, account) || sliceContains(g.Pending, account) {
				g.Members = sliceRemove(g.Members, account)
				g.Pending = sliceRemove(g.Pending, account)
				changed = append(changed, name)
			}
		}
		if len(changed) == 0 {
			return nil
		}
		return saveGroups(path, gf)
	})
	sort.Strings(changed)
	return changed, err
}

// OrgGroups lists the groups an organization owns, sorted.
func OrgGroups(shmemRoot, slug string) ([]string, error) {
	gf, err := loadGroups(groupsPath(shmemRoot))
	if err != nil {
		return nil, err
	}
	var out []string
	for name, g := range gf.Groups {
		if g.Owner == slug {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// GroupExists reports whether a group is on record, or is an
// organization's admins group.
func GroupExists(shmemRoot, fullName string) (bool, error) {
	if _, ok := adminsGroupOf(fullName); ok {
		return true, nil
	}
	gf, err := loadGroups(groupsPath(shmemRoot))
	if err != nil {
		return false, err
	}
	_, ok := gf.Groups[fullName]
	return ok, nil
}
