package permissions

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

// fakeOrgs is an OrgResolver over fixed maps.
type fakeOrgs struct {
	org    map[string]string // account → slug ("" entries default to "default")
	admins map[string]bool   // account → admin of its organization
	slugs  map[string]bool
}

func (f fakeOrgs) OrgOf(a string) (string, bool) {
	slug := f.org[a]
	if slug == "" {
		slug = "default"
	}
	return slug, f.admins[a]
}
func (f fakeOrgs) IsOrg(n string) bool { return f.slugs[n] }
func (f fakeOrgs) Admins(slug string) []string {
	var out []string
	for a, ok := range f.admins {
		if s, _ := f.OrgOf(a); ok && s == slug {
			out = append(out, a)
		}
	}
	return out
}

func withOrgs(t *testing.T) *fakeOrgs {
	t.Helper()
	f := &fakeOrgs{
		org:    map[string]string{"alice": "acme", "bob": "acme", "carol": "acme", "zed": "beta"},
		admins: map[string]bool{"alice": true},
		slugs:  map[string]bool{"default": true, "acme": true, "beta": true},
	}
	SetOrgs(f)
	t.Cleanup(func() { SetOrgs(nil) })
	return f
}

func TestGroupsStayInsideAnOrg(t *testing.T) {
	f := withOrgs(t)
	root := t.TempDir()
	if err := CreateGroup(root, "bob", "team"); err != nil {
		t.Fatal(err)
	}
	if err := InviteToGroup(root, "bob", "team", "zed"); !errors.Is(err, ErrCrossOrg) {
		t.Fatalf("inviting across organizations: %v", err)
	}
	if err := InviteToGroup(root, "bob", "team", "dave"); !errors.Is(err, ErrCrossOrg) {
		t.Fatalf("inviting a default-org account into acme's group: %v", err)
	}
	if err := InviteToGroup(root, "bob", "team", "carol"); err != nil {
		t.Fatal(err)
	}
	// Carol changes organization before accepting: the accept is refused.
	f.org["carol"] = "beta"
	if err := AcceptInvitation(root, "carol", "bob/team"); !errors.Is(err, ErrCrossOrg) {
		t.Fatalf("accepting from another organization: %v", err)
	}
	f.org["carol"] = "acme"
	if err := AcceptInvitation(root, "carol", "bob/team"); err != nil {
		t.Fatal(err)
	}
}

func TestOrgGroupsAreManagedByAdmins(t *testing.T) {
	withOrgs(t)
	root := t.TempDir()
	if err := CreateOrgGroup(root, "bob", "acme", "eng"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("member creating an org group: %v", err)
	}
	if err := CreateOrgGroup(root, "zed", "acme", "eng"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("outsider creating an org group: %v", err)
	}
	if err := CreateOrgGroup(root, "alice", "acme", AdminsGroupName); !errors.Is(err, ErrGroupExists) {
		t.Fatalf("creating the built-in admins group: %v", err)
	}
	if err := CreateOrgGroup(root, "alice", "acme", "eng"); err != nil {
		t.Fatal(err)
	}
	if err := InviteToGroup(root, "bob", "acme/eng", "carol"); !errors.Is(err, ErrNotGroupOwner) {
		t.Fatalf("member inviting to an org group: %v", err)
	}
	if err := InviteToGroup(root, "alice", "acme/eng", "bob"); err != nil {
		t.Fatal(err)
	}
	if err := AcceptInvitation(root, "bob", "acme/eng"); err != nil {
		t.Fatal(err)
	}
	// An admin who is not a member can still read the roster.
	if err := RemoveFromGroup(root, "alice", "acme/eng", "alice"); err != nil {
		t.Fatal(err)
	}
	members, _, err := GetGroupMembers(root, "alice", "acme/eng")
	if err != nil || !reflect.DeepEqual(members, []string{"bob"}) {
		t.Fatalf("roster for an admin outside the group: %v, %v", members, err)
	}
	if _, _, err := GetGroupMembers(root, "carol", "acme/eng"); !errors.Is(err, ErrUserNotInGroup) {
		t.Fatalf("roster for a non-member: %v", err)
	}
	groups, err := OrgGroups(root, "acme")
	if err != nil || !reflect.DeepEqual(groups, []string{"acme/eng"}) {
		t.Fatalf("org groups = %v, %v", groups, err)
	}
	if err := DeleteGroup(root, "bob", "acme/eng"); !errors.Is(err, ErrNotGroupOwner) {
		t.Fatalf("member deleting an org group: %v", err)
	}
	if err := DeleteGroup(root, "alice", "acme/eng"); err != nil {
		t.Fatal(err)
	}
}

func TestAdminsGroupIsComputed(t *testing.T) {
	f := withOrgs(t)
	root := t.TempDir()
	for user, want := range map[string]bool{"alice": true, "bob": false, "zed": false} {
		got, err := IsGroupMember(root, user, "acme/admins")
		if err != nil || got != want {
			t.Errorf("%s in acme/admins = %v, %v; want %v", user, got, err, want)
		}
	}
	members, _, err := GetGroupMembers(root, "bob", "acme/admins")
	if err != nil || !reflect.DeepEqual(members, []string{"alice"}) {
		t.Fatalf("admins as a member sees them: %v, %v", members, err)
	}
	if _, _, err := GetGroupMembers(root, "zed", "acme/admins"); err == nil {
		t.Fatal("an outsider read another organization's admins")
	}
	f.admins["bob"] = true
	if in, _ := IsGroupMember(root, "bob", "acme/admins"); !in {
		t.Fatal("a new admin is not in the admins group")
	}
}

func TestLeaveRemoveAndStrip(t *testing.T) {
	withOrgs(t)
	root := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(CreateGroup(root, "bob", "team"))
	must(CreateGroup(root, "carol", "side"))
	must(InviteToGroup(root, "bob", "team", "carol"))
	must(AcceptInvitation(root, "carol", "bob/team"))
	must(InviteToGroup(root, "bob", "team", "alice"))
	must(InviteToGroup(root, "carol", "side", "bob"))
	must(AcceptInvitation(root, "bob", "carol/side"))

	if err := LeaveGroup(root, "bob", "bob/team"); err == nil {
		t.Fatal("an owner left their own group")
	}
	if err := RemoveFromGroup(root, "carol", "bob/team", "alice"); !errors.Is(err, ErrNotGroupOwner) {
		t.Fatalf("member removing from a group: %v", err)
	}
	if err := RemoveFromGroup(root, "bob", "team", "bob"); err == nil {
		t.Fatal("an owner was removed from their own group")
	}
	// An invitee can turn the invitation down, and a manager can
	// withdraw one.
	must(LeaveGroup(root, "alice", "bob/team"))
	if err := LeaveGroup(root, "alice", "bob/team"); !errors.Is(err, ErrUserNotInGroup) {
		t.Fatalf("leaving twice: %v", err)
	}

	memberOf, owned, err := GroupsHolding(root, "bob")
	must(err)
	if !reflect.DeepEqual(memberOf, []string{"carol/side"}) || !reflect.DeepEqual(owned, []string{"bob/team"}) {
		t.Fatalf("bob held by %v and %v", memberOf, owned)
	}
	changed, err := StripAccount(root, "bob")
	must(err)
	if !reflect.DeepEqual(changed, []string{"bob/team", "carol/side"}) {
		t.Fatalf("strip changed %v", changed)
	}
	if in, _ := IsGroupMember(root, "carol", "bob/team"); in {
		t.Fatal("carol still in the group bob owns")
	}
	if in, _ := IsGroupMember(root, "bob", "bob/team"); !in {
		t.Fatal("bob lost his own group")
	}
	if in, _ := IsGroupMember(root, "bob", "carol/side"); in {
		t.Fatal("bob still in carol's group")
	}
	if memberOf, owned, _ := GroupsHolding(root, "bob"); len(memberOf)+len(owned) != 0 {
		t.Fatalf("bob still held: %v %v", memberOf, owned)
	}
	if changed, _ := StripAccount(root, "bob"); len(changed) != 0 {
		t.Fatalf("second strip changed %v", changed)
	}
}

func TestOrgProjectGrants(t *testing.T) {
	withOrgs(t)
	root := t.TempDir()
	path := filepath.Join(root, "orgs", "acme", "projects", "eng-memory")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mkdir(t, path)
	must(InitOrgProject(path, "acme", "bob"))
	must(CreateGroup(root, "bob", "team"))
	must(CreateGroup(root, "zed", "outside"))
	must(CreateGroup(root, "carol", "hers"))

	perms := func(user string) string {
		p, err := OrgProjectPerms(root, path, "acme", user)
		must(err)
		return p
	}
	if perms("alice") != PermRW || perms("bob") != "" || perms("zed") != "" {
		t.Fatalf("before grants: alice=%q bob=%q zed=%q", perms("alice"), perms("bob"), perms("zed"))
	}
	if _, err := GrantOrgProject(root, path, "acme", "bob", "zed/outside", "rw"); !errors.Is(err, ErrCrossOrg) {
		t.Fatalf("granting another organization's group: %v", err)
	}
	if _, err := GrantOrgProject(root, path, "acme", "bob", "carol/hers", "rw"); !errors.Is(err, ErrPermissionDenied) {
		t.Fatalf("granting a group the caller is not in: %v", err)
	}
	if _, err := GrantOrgProject(root, path, "acme", "bob", "acme/admins", "rw"); err == nil {
		t.Fatal("granted the admins group, which already has access")
	}
	if _, err := GrantOrgProject(root, path, "acme", "bob", "nope", "rw"); !errors.Is(err, ErrGroupNotFound) {
		t.Fatalf("granting a missing group: %v", err)
	}
	full, err := GrantOrgProject(root, path, "acme", "bob", "team", "r")
	must(err)
	if full != "bob/team" || perms("bob") != PermRead {
		t.Fatalf("grant = %q, bob has %q", full, perms("bob"))
	}
	for user, want := range map[string]bool{"alice": true, "bob": true, "carol": false, "zed": false} {
		got, err := ManagesOrgProject(path, "acme", user)
		must(err)
		if got != want {
			t.Errorf("%s manages the project = %v, want %v", user, got, want)
		}
	}
	pp, err := LoadProjectPermissions(path)
	must(err)
	if pp.Owner != "acme" || pp.CreatedBy != "bob" {
		t.Fatalf("permissions file = %+v", pp)
	}
	must(RevokeOrgProject(path, "bob", "team"))
	if perms("bob") != "" {
		t.Fatal("grant survived revoke")
	}
}

// With no resolver there are no organizations: groups behave as they
// did before.
func TestNoResolverNoBoundary(t *testing.T) {
	SetOrgs(nil)
	root := t.TempDir()
	if err := CreateGroup(root, "bob", "team"); err != nil {
		t.Fatal(err)
	}
	if err := InviteToGroup(root, "bob", "team", "anyone"); err != nil {
		t.Fatal(err)
	}
	if err := AcceptInvitation(root, "anyone", "bob/team"); err != nil {
		t.Fatal(err)
	}
	if in, _ := IsGroupMember(root, "bob", "acme/admins"); in {
		t.Fatal("an admins group with no organizations")
	}
}

func mkdir(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
}
