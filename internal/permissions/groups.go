// Package permissions implements unix-style group and project permissions
// for multi-user shmem servers.
package permissions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// Sentinel errors for group operations.
var (
	ErrGroupNotFound = errors.New("group not found")
	// ErrInvalidPermission marks a permission that isn't r or rw.
	ErrInvalidPermission = errors.New("invalid permission")
	// ErrNoGrant marks revoking a group's grant that doesn't exist.
	ErrNoGrant          = errors.New("no such grant")
	ErrGroupExists      = errors.New("group already exists")
	ErrNotGroupOwner    = errors.New("only the group owner can perform this action")
	ErrUserNotInGroup   = errors.New("user is not a member of this group")
	ErrNoPendingInvite  = errors.New("no pending invitation for this user")
	ErrAlreadyMember    = errors.New("user is already a member")
	ErrAlreadyPending   = errors.New("user already has a pending invitation")
	ErrInvalidGroupName = errors.New("invalid group name")
)

// Group represents a user-created group with members and pending invitations.
type Group struct {
	Owner   string   `json:"owner"`
	Members []string `json:"members"`
	Pending []string `json:"pending,omitempty"`
}

// GroupsFile is the on-disk format for groups.json.
type GroupsFile struct {
	Groups map[string]*Group `json:"groups"`
}

// groupNameRe validates the local part of a group name (after owner/).
var groupNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*[a-z0-9]$|^[a-z0-9]$`)

const maxGroupNameLength = 64

// ValidateGroupName validates a fully-qualified group name ("owner/name").
func ValidateGroupName(fullName string) (owner, name string, err error) {
	parts := strings.SplitN(fullName, "/", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("%w: must be owner/name format: %q", ErrInvalidGroupName, fullName)
	}
	owner, name = parts[0], parts[1]
	if len(name) > maxGroupNameLength {
		return "", "", fmt.Errorf("%w: name exceeds %d characters", ErrInvalidGroupName, maxGroupNameLength)
	}
	if !groupNameRe.MatchString(name) {
		return "", "", fmt.Errorf("%w: must be lowercase alphanumeric with hyphens: %q", ErrInvalidGroupName, name)
	}
	return owner, name, nil
}

// OwnGroup resolves a group named as on create: a bare name is the
// caller's own group (caller/name); an owner/name is returned as is.
func OwnGroup(callerUser, name string) string {
	if name == "" || callerUser == "" || strings.Contains(name, "/") {
		return name
	}
	return callerUser + "/" + name
}

// groupNotFound reports a missing group, named as resolved, saying how
// to name one when the caller gave a bare name.
func groupNotFound(given, resolved string) error {
	switch {
	case strings.Contains(given, "/"):
		return fmt.Errorf("%w: %q", ErrGroupNotFound, resolved)
	case given != resolved:
		return fmt.Errorf("%w: %q (a bare name is a group you own; name anyone else's as owner/name)", ErrGroupNotFound, resolved)
	}
	return fmt.Errorf("%w: %q (name a group you don't own as owner/name)", ErrGroupNotFound, resolved)
}

// loadGroups reads groups.json. Returns empty GroupsFile if file does not exist.
func loadGroups(path string) (*GroupsFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return &GroupsFile{Groups: make(map[string]*Group)}, nil
		}
		return nil, fmt.Errorf("read groups file: %w", err)
	}
	var gf GroupsFile
	if err := json.Unmarshal(data, &gf); err != nil {
		return nil, fmt.Errorf("parse groups file: %w", err)
	}
	if gf.Groups == nil {
		gf.Groups = make(map[string]*Group)
	}
	return &gf, nil
}

// saveGroups writes groups.json atomically (write to .tmp, rename).
func saveGroups(path string, gf *GroupsFile) error {
	data, err := json.MarshalIndent(gf, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal groups: %w", err)
	}
	tmpPath := path + ".tmp"
	if err := os.WriteFile(tmpPath, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write groups tmp: %w", err)
	}
	return os.Rename(tmpPath, path)
}

// CreateGroup creates a new group. The caller becomes the owner and first member.
func CreateGroup(shmemRoot, callerUser, localName string) error {
	fullName := callerUser + "/" + localName
	if _, _, err := ValidateGroupName(fullName); err != nil {
		return err
	}
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		if _, exists := gf.Groups[fullName]; exists {
			return fmt.Errorf("%w: %q", ErrGroupExists, fullName)
		}
		gf.Groups[fullName] = &Group{
			Owner:   callerUser,
			Members: []string{callerUser},
		}
		return saveGroups(path, gf)
	})
}

// DeleteGroup deletes a group. Only the owner can delete; a bare name
// is the caller's own group (OwnGroup).
//
// The grants to the group in the projects under accountRoots go first:
// a grant left behind would open its project to whoever joins a later
// group of the same name. A failure there leaves the group in place,
// so the delete can be retried.
func DeleteGroup(shmemRoot, callerUser, fullName string, accountRoots []string) error {
	given := fullName
	fullName = OwnGroup(callerUser, fullName)
	gf, err := loadGroups(groupsPath(shmemRoot))
	if err != nil {
		return err
	}
	g, exists := gf.Groups[fullName]
	if !exists {
		return groupNotFound(given, fullName)
	}
	if g.Owner != callerUser {
		return ErrNotGroupOwner
	}
	for _, root := range accountRoots {
		entries, _ := os.ReadDir(filepath.Join(root, "projects"))
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			projectPath := filepath.Join(root, "projects", e.Name())
			// A project whose permissions can't be read is skipped:
			// one account's damaged record mustn't stop every owner
			// on the server from deleting a group.
			pp, err := LoadProjectPermissions(projectPath)
			if err != nil || pp == nil || !grantsGroup(pp, fullName) {
				continue
			}
			if _, err := DropGrants(projectPath, []string{fullName}); err != nil {
				return fmt.Errorf("remove the grant to %q from project %q: %w", fullName, e.Name(), err)
			}
		}
	}
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		g, exists := gf.Groups[fullName]
		if !exists {
			return groupNotFound(given, fullName)
		}
		if g.Owner != callerUser {
			return ErrNotGroupOwner
		}
		delete(gf.Groups, fullName)
		return saveGroups(path, gf)
	})
}

// grantsGroup reports whether pp holds a grant to group.
func grantsGroup(pp *ProjectPermissions, group string) bool {
	for _, g := range pp.Grants {
		if g.Group == group {
			return true
		}
	}
	return false
}

// InviteToGroup adds a user to the pending list. Only the owner can
// invite; a bare name is the caller's own group (OwnGroup).
func InviteToGroup(shmemRoot, callerUser, fullName, targetUser string) error {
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
		if g.Owner != callerUser {
			return ErrNotGroupOwner
		}
		if sliceContains(g.Members, targetUser) {
			return ErrAlreadyMember
		}
		if sliceContains(g.Pending, targetUser) {
			return ErrAlreadyPending
		}
		g.Pending = append(g.Pending, targetUser)
		return saveGroups(path, gf)
	})
}

// AcceptInvitation moves a user from pending to members.
func AcceptInvitation(shmemRoot, callerUser, fullName string) error {
	return withGroupsLock(shmemRoot, func(path string) error {
		gf, err := loadGroups(path)
		if err != nil {
			return err
		}
		g, exists := gf.Groups[fullName]
		if !exists {
			return groupNotFound(fullName, fullName)
		}
		if !sliceContains(g.Pending, callerUser) {
			return ErrNoPendingInvite
		}
		g.Pending = sliceRemove(g.Pending, callerUser)
		g.Members = append(g.Members, callerUser)
		return saveGroups(path, gf)
	})
}

// ListGroupsForUser returns groups the user owns, belongs to, and has pending invites for.
func ListGroupsForUser(shmemRoot, callerUser string) (owned, member, pending []string, err error) {
	path := groupsPath(shmemRoot)
	gf, err := loadGroups(path)
	if err != nil {
		return nil, nil, nil, err
	}
	for name, g := range gf.Groups {
		if g.Owner == callerUser {
			owned = append(owned, name)
		} else if sliceContains(g.Members, callerUser) {
			member = append(member, name)
		}
		if sliceContains(g.Pending, callerUser) {
			pending = append(pending, name)
		}
	}
	return
}

// GetGroupMembers returns the members and pending invitations of a group.
// Caller must be a member of the group; a bare name is the caller's own
// group (OwnGroup).
func GetGroupMembers(shmemRoot, callerUser, fullName string) (members, pendingUsers []string, err error) {
	given := fullName
	fullName = OwnGroup(callerUser, fullName)
	path := groupsPath(shmemRoot)
	gf, err := loadGroups(path)
	if err != nil {
		return nil, nil, err
	}
	g, exists := gf.Groups[fullName]
	if !exists {
		return nil, nil, groupNotFound(given, fullName)
	}
	if !sliceContains(g.Members, callerUser) {
		return nil, nil, ErrUserNotInGroup
	}
	return g.Members, g.Pending, nil
}

// ownGroupExists resolves a group named as on create (OwnGroup) and
// reports a missing one as groupNotFound does.
func ownGroupExists(shmemRoot, callerUser, name string) (string, error) {
	full := OwnGroup(callerUser, name)
	gf, err := loadGroups(groupsPath(shmemRoot))
	if err != nil {
		return full, err
	}
	if _, ok := gf.Groups[full]; !ok {
		return full, groupNotFound(name, full)
	}
	return full, nil
}

// IsGroupMember checks if a user is a member (not pending) of a group.
func IsGroupMember(shmemRoot, user, fullName string) (bool, error) {
	path := groupsPath(shmemRoot)
	gf, err := loadGroups(path)
	if err != nil {
		return false, err
	}
	g, exists := gf.Groups[fullName]
	if !exists {
		return false, nil
	}
	return sliceContains(g.Members, user), nil
}

func sliceContains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func sliceRemove(s []string, v string) []string {
	out := make([]string, 0, len(s))
	for _, x := range s {
		if x != v {
			out = append(out, x)
		}
	}
	return out
}

// marked is an error that also matches mark (errors.Is) without changing
// its message.
type marked struct {
	error
	mark error
}

func (m marked) Unwrap() []error { return []error{m.error, m.mark} }
