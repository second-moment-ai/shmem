package permissions

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Permission letters. A grant's perms string is "r" or "rw":
//
//	r — read the project's facts (implied by every grant: membership
//	    in any grant is consent to receive the project's content)
//	w — write into the project: share facts, amend, unshare, delete
//
// Two bits are the whole model. A co-writable space is a dedicated
// project the owner grants rw on — since shared units are just facts,
// "may publish here" and "may write facts here" are the same thing.
// Keep capture projects and share targets separate: w on a space means
// members can write and retract anything in it (trusted-group model;
// the attributed event log is the accountability mechanism).
const (
	PermRead  = "r"
	PermWrite = "w"
	PermRW    = "rw"
)

// ErrPermissionDenied is returned when a user lacks access to a project.
var ErrPermissionDenied = errors.New("permission denied")

// readOnlyPhrase marks a write refused because the caller's grant is
// read-only. Clients detect that refusal across the wire, where only
// the message survives, so this text is a wire contract: changing it
// breaks older clients' detection (they would treat a read-only space
// as a hard failure). ReadOnlyError is the only producer and
// IsReadOnlyRefusal the only reader.
const readOnlyPhrase = "is read-only"

// ReadOnlyError is the refusal for a write under a read-only grant.
func ReadOnlyError(granted string) error {
	return fmt.Errorf("%w: your grant (%s) %s", ErrPermissionDenied, granted, readOnlyPhrase)
}

// IsReadOnlyRefusal reports whether err is a read-only refusal from
// ReadOnlyError, including one that crossed the wire as text. Other
// permission failures (unknown owner, deleted project, revoked access)
// are not.
func IsReadOnlyRefusal(err error) bool {
	return err != nil &&
		strings.Contains(err.Error(), ErrPermissionDenied.Error()) &&
		strings.Contains(err.Error(), readOnlyPhrase)
}

// Grant gives one group a permission set on a project.
type Grant struct {
	Group string `json:"group"`
	Perms string `json:"perms"` // "r" or "rw"
}

// ProjectPermissions is the on-disk format for .permissions.json in a
// project directory: the owner plus any number of group grants.
type ProjectPermissions struct {
	Owner  string  `json:"owner"`
	Grants []Grant `json:"grants,omitempty"`
	// CreatedBy is the account that created an organization's project,
	// or moved it there: it manages the project's grants alongside the
	// organization's admins. Empty for an account's own project.
	CreatedBy string `json:"created_by,omitempty"`

	// Legacy single-group fields (pre-multi-grant format). Read for
	// backward compatibility and folded into Grants on load; never
	// written back.
	Group      string `json:"group,omitempty"`
	OwnerPerms string `json:"owner_perms,omitempty"`
	GroupPerms string `json:"group_perms,omitempty"`
}

// NormalizePerms validates and canonicalizes a perms string: letters
// from "rw" in any order, deduplicated, with r always included (every
// grant implies read).
func NormalizePerms(perm string) (string, error) {
	if perm == "" {
		return "", fmt.Errorf("empty permission (use r or rw)")
	}
	var hasW bool
	for _, c := range perm {
		switch c {
		case 'r':
		case 'w':
			hasW = true
		default:
			return "", fmt.Errorf("invalid permission %q: only r (read) and w (write) allowed", perm)
		}
	}
	if hasW {
		return PermRW, nil
	}
	return PermRead, nil
}

// PermsAllow reports whether a granted perms string satisfies a
// required permission letter. Every grant implies r.
func PermsAllow(granted, required string) bool {
	switch required {
	case PermRead:
		return granted != ""
	case PermWrite:
		return strings.Contains(granted, "w")
	}
	return false
}

// LoadProjectPermissions reads .permissions.json from a project directory.
// Returns nil, nil if the file does not exist (backward compatible — owner-only).
// Legacy single-group files are normalized into the Grants list.
func LoadProjectPermissions(projectPath string) (*ProjectPermissions, error) {
	path := filepath.Join(projectPath, ".permissions.json")
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read permissions: %w", err)
	}
	var pp ProjectPermissions
	if err := json.Unmarshal(data, &pp); err != nil {
		return nil, fmt.Errorf("parse permissions: %w", err)
	}
	if pp.Group != "" {
		found := false
		for _, g := range pp.Grants {
			if g.Group == pp.Group {
				found = true
				break
			}
		}
		if !found {
			// Fold only when the legacy entry carried real perms: an
			// empty/garbled group_perms never granted access, so
			// defaulting it to read here would WIDEN access on upgrade.
			if perms, err := NormalizePerms(pp.GroupPerms); err == nil {
				pp.Grants = append(pp.Grants, Grant{Group: pp.Group, Perms: perms})
			}
		}
	}
	pp.Group, pp.GroupPerms, pp.OwnerPerms = "", "", ""
	return &pp, nil
}

// SaveProjectPermissions writes .permissions.json to a project directory.
// Always writes the multi-grant format (legacy fields are cleared).
func SaveProjectPermissions(projectPath string, pp *ProjectPermissions) error {
	pp.Group, pp.GroupPerms, pp.OwnerPerms = "", "", ""
	data, err := json.MarshalIndent(pp, "", "  ")
	if err != nil {
		return fmt.Errorf("marshal permissions: %w", err)
	}
	path := filepath.Join(projectPath, ".permissions.json")
	return os.WriteFile(path, append(data, '\n'), 0600)
}

// UserRegistry maps usernames to their filesystem root paths.
// Built from keys.json at server startup. Immutable after construction.
type UserRegistry struct {
	users map[string]string
}

// NewUserRegistry creates a registry from user→root mappings.
func NewUserRegistry(users map[string]string) *UserRegistry {
	m := make(map[string]string, len(users))
	for k, v := range users {
		m[k] = v
	}
	return &UserRegistry{users: m}
}

// LookupRoot returns the filesystem root for a user, or empty string if unknown.
func (r *UserRegistry) LookupRoot(user string) string {
	if r == nil {
		return ""
	}
	return r.users[user]
}

// AllUsers returns all registered user names.
func (r *UserRegistry) AllUsers() []string {
	if r == nil {
		return nil
	}
	users := make([]string, 0, len(r.users))
	for u := range r.users {
		users = append(users, u)
	}
	return users
}

// ParseProjectRef parses a project reference like "alice/my-app" or "my-app".
// Returns (owner, projectName, isCrossUser).
func ParseProjectRef(ref string) (owner, projectName string, isCrossUser bool) {
	if i := strings.IndexByte(ref, '/'); i >= 0 {
		return ref[:i], ref[i+1:], true
	}
	return "", ref, false
}

// GrantedPerms returns the union of permission letters callerUser holds
// on a project through group membership ("" when none). The owner is
// not special-cased here — callers check ownership first.
func GrantedPerms(shmemRoot, projectPath, callerUser string) (string, error) {
	pp, err := LoadProjectPermissions(projectPath)
	if err != nil {
		return "", err
	}
	if pp == nil || len(pp.Grants) == 0 {
		return "", nil
	}
	var union string
	for _, g := range pp.Grants {
		isMember, err := IsGroupMember(shmemRoot, callerUser, g.Group)
		if err != nil {
			return "", fmt.Errorf("check group membership: %w", err)
		}
		if !isMember {
			continue
		}
		for _, c := range g.Perms {
			if !strings.ContainsRune(union, c) {
				union += string(c)
			}
		}
	}
	return union, nil
}

// CheckAccess verifies that callerUser has the required access level to a project.
//
// Logic:
//  1. Owner always has full access.
//  2. If no .permissions.json exists, only the owner has access.
//  3. Otherwise, the union of grants for groups callerUser belongs to
//     must satisfy requiredPerm (see PermsAllow).
func CheckAccess(shmemRoot, projectPath, callerUser, projectOwner, requiredPerm string) error {
	if callerUser == projectOwner {
		return nil
	}

	pp, err := LoadProjectPermissions(projectPath)
	if err != nil {
		return err
	}
	if pp == nil || len(pp.Grants) == 0 {
		return fmt.Errorf("%w: project has no sharing configured", ErrPermissionDenied)
	}

	granted, err := GrantedPerms(shmemRoot, projectPath, callerUser)
	if err != nil {
		return err
	}
	if granted == "" {
		return fmt.Errorf("%w: not a member of any group with access to this project", ErrPermissionDenied)
	}
	if !PermsAllow(granted, requiredPerm) {
		if requiredPerm == PermWrite {
			return ReadOnlyError(granted)
		}
		return fmt.Errorf("%w: your grant (%s) does not allow %q", ErrPermissionDenied, granted, requiredPerm)
	}
	return nil
}

// ShareProject grants (or updates) a group's permissions on a project.
// Only the owner can share. Other grants on the project are preserved.
func ShareProject(shmemRoot, projectPath, callerUser, projectOwner, groupName, perm string) error {
	if callerUser != projectOwner {
		return fmt.Errorf("%w: only the project owner can share", ErrPermissionDenied)
	}

	// Validate group exists; a bare name is the caller's own group.
	groupName, err := ownGroupExists(shmemRoot, callerUser, groupName)
	if err != nil {
		return err
	}
	isMember, err := IsGroupMember(shmemRoot, callerUser, groupName)
	if err != nil {
		return err
	}
	if !isMember {
		return fmt.Errorf("%w: you are not a member of group %q", ErrPermissionDenied, groupName)
	}

	perms, err := NormalizePerms(perm)
	if err != nil {
		return err
	}

	return setGrant(projectPath, projectOwner, "", groupName, perms)
}

// setGrant grants (or updates) a group's permissions on a project,
// creating its permissions file with owner (and createdBy) when it has
// none. It serializes the load-modify-save: independent group grants
// coexist in the Grants list, so two concurrent shares must not each
// save their own snapshot and drop the other's grant.
func setGrant(projectPath, owner, createdBy, groupName, perms string) error {
	return withProjectPermsLock(projectPath, func() error {
		pp, err := LoadProjectPermissions(projectPath)
		if err != nil {
			return err
		}
		if pp == nil {
			pp = &ProjectPermissions{Owner: owner, CreatedBy: createdBy}
		}
		if groupName == "" {
			return SaveProjectPermissions(projectPath, pp)
		}
		updated := false
		for i := range pp.Grants {
			if pp.Grants[i].Group == groupName {
				pp.Grants[i].Perms = perms
				updated = true
				break
			}
		}
		if !updated {
			pp.Grants = append(pp.Grants, Grant{Group: groupName, Perms: perms})
		}
		return SaveProjectPermissions(projectPath, pp)
	})
}

// InitOrgProject writes the permissions file of a new organization
// project: owned by the organization slug, created by createdBy, with
// no grants yet.
func InitOrgProject(projectPath, slug, createdBy string) error {
	return setGrant(projectPath, slug, createdBy, "", "")
}

// GrantOrgProject grants (or updates) a group's permissions on an
// organization's project. The caller has already checked that callerUser
// may manage the project's grants (ManagesOrgProject). The group must
// belong to the same organization: one the organization owns, or one
// owned by a member, which callerUser must then belong to, as
// ShareProject requires of an owner.
func GrantOrgProject(shmemRoot, projectPath, slug, callerUser, groupName, perm string) (string, error) {
	groupName = OwnGroup(callerUser, groupName)
	if _, ok := adminsGroupOf(groupName); ok {
		return groupName, fmt.Errorf("the admins of %s already have full access to its projects", slug)
	}
	exists, err := GroupExists(shmemRoot, groupName)
	if err != nil {
		return groupName, err
	}
	if !exists {
		return groupName, fmt.Errorf("%w: %q", ErrGroupNotFound, groupName)
	}
	owner, _, _ := strings.Cut(groupName, "/")
	if got := GroupOrg(owner); got != slug {
		return groupName, fmt.Errorf("%w: group %s belongs to %q, and the project to %q", ErrCrossOrg, groupName, got, slug)
	}
	if owner != slug {
		isMember, err := IsGroupMember(shmemRoot, callerUser, groupName)
		if err != nil {
			return groupName, err
		}
		if !isMember {
			return groupName, fmt.Errorf("%w: you are not a member of group %q", ErrPermissionDenied, groupName)
		}
	}
	perms, err := NormalizePerms(perm)
	if err != nil {
		return groupName, err
	}
	return groupName, setGrant(projectPath, slug, "", groupName, perms)
}

// RevokeOrgProject removes a group's grant from an organization's
// project ("" removes every grant). The caller has checked authority.
func RevokeOrgProject(projectPath, callerUser, groupName string) error {
	return withProjectPermsLock(projectPath, func() error {
		return unshareLocked(projectPath, groupName, OwnGroup(callerUser, groupName))
	})
}

// ManagesOrgProject reports whether user may change an organization
// project's grants: an admin of the organization, or the project's
// creator while still a member.
func ManagesOrgProject(projectPath, slug, user string) (bool, error) {
	switch orgRole(user, slug) {
	case roleAdmin:
		return true, nil
	case roleNone:
		return false, nil
	}
	pp, err := LoadProjectPermissions(projectPath)
	if err != nil || pp == nil {
		return false, err
	}
	return pp.CreatedBy == user, nil
}

// OrgProjectPerms returns the permission letters user holds on an
// organization's project: full for the organization's admins, the union
// of group grants for its other members, none for anyone outside it.
func OrgProjectPerms(shmemRoot, projectPath, slug, user string) (string, error) {
	switch orgRole(user, slug) {
	case roleAdmin:
		return PermRW, nil
	case roleNone:
		return "", nil
	}
	return GrantedPerms(shmemRoot, projectPath, user)
}

// UnshareProject removes group access from a project. Only the owner
// can unshare. groupName selects one grant, named as ShareProject takes
// it (a bare name is the caller's own group); "" removes every grant.
func UnshareProject(projectPath, callerUser, projectOwner, groupName string) error {
	if callerUser != projectOwner {
		return fmt.Errorf("%w: only the project owner can unshare", ErrPermissionDenied)
	}

	return withProjectPermsLock(projectPath, func() error {
		return unshareLocked(projectPath, groupName, OwnGroup(callerUser, groupName))
	})
}

// unshareLocked performs the read-modify-save; callers hold the
// per-project perms lock.
// full is groupName resolved (OwnGroup); a grant under either matches.
func unshareLocked(projectPath, groupName, full string) error {
	pp, err := LoadProjectPermissions(projectPath)
	if err != nil {
		return err
	}
	if pp == nil {
		return nil
	}

	if groupName == "" {
		pp.Grants = nil
	} else {
		kept := pp.Grants[:0]
		found := false
		for _, g := range pp.Grants {
			if g.Group == groupName || g.Group == full {
				found = true
				continue
			}
			kept = append(kept, g)
		}
		if !found {
			return fmt.Errorf("group %q has no grant on this project", full)
		}
		pp.Grants = kept
	}
	return SaveProjectPermissions(projectPath, pp)
}
