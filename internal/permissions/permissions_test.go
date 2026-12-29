package permissions

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// helper to create a temp shmem root.
func tmpRoot(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// helper to create a project directory inside a user root.
func mkProject(t *testing.T, userRoot, projectName string) string {
	t.Helper()
	p := filepath.Join(userRoot, "projects", projectName)
	if err := os.MkdirAll(p, 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

// --- Group CRUD ---

func TestCreateGroup(t *testing.T) {
	root := tmpRoot(t)

	if err := CreateGroup(root, "alice", "team-a"); err != nil {
		t.Fatal(err)
	}

	// Verify membership.
	ok, err := IsGroupMember(root, "alice", "alice/team-a")
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		t.Error("owner should be a member of their own group")
	}
}

func TestCreateGroupDuplicate(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	err := CreateGroup(root, "alice", "team-a")
	if err == nil {
		t.Fatal("expected error for duplicate group")
	}
}

func TestCreateGroupInvalidName(t *testing.T) {
	root := tmpRoot(t)

	cases := []string{"UPPER", "has space", "-leading", "trailing-", "a/b"}
	for _, name := range cases {
		if err := CreateGroup(root, "alice", name); err == nil {
			t.Errorf("expected error for invalid name %q", name)
		}
	}
}

func TestDeleteGroup(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	if err := DeleteGroup(root, "alice", "alice/team-a", nil); err != nil {
		t.Fatal(err)
	}

	ok, _ := IsGroupMember(root, "alice", "alice/team-a")
	if ok {
		t.Error("group should not exist after delete")
	}
}

func TestDeleteGroupNotOwner(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	err := DeleteGroup(root, "bob", "alice/team-a", nil)
	if err == nil {
		t.Fatal("non-owner should not be able to delete")
	}
}

// --- Invite / Accept ---

func TestInviteAcceptFlow(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	// Invite bob.
	if err := InviteToGroup(root, "alice", "alice/team-a", "bob"); err != nil {
		t.Fatal(err)
	}

	// Bob not yet a member.
	ok, _ := IsGroupMember(root, "bob", "alice/team-a")
	if ok {
		t.Error("bob should not be a member before accepting")
	}

	// Bob sees pending invite.
	_, _, pending, err := ListGroupsForUser(root, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if !sliceContains(pending, "alice/team-a") {
		t.Error("bob should see pending invite")
	}

	// Bob accepts.
	if err := AcceptInvitation(root, "bob", "alice/team-a"); err != nil {
		t.Fatal(err)
	}

	// Now bob is a member.
	ok, _ = IsGroupMember(root, "bob", "alice/team-a")
	if !ok {
		t.Error("bob should be a member after accepting")
	}
}

func TestInviteNotOwner(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	err := InviteToGroup(root, "bob", "alice/team-a", "carol")
	if err == nil {
		t.Fatal("non-owner should not be able to invite")
	}
}

func TestInviteAlreadyMember(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	err := InviteToGroup(root, "alice", "alice/team-a", "alice")
	if err == nil {
		t.Fatal("should not invite existing member")
	}
}

func TestAcceptWithoutInvite(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	err := AcceptInvitation(root, "bob", "alice/team-a")
	if err == nil {
		t.Fatal("should not accept without pending invite")
	}
}

// --- ListGroupsForUser ---

func TestListGroupsForUser(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")
	_ = CreateGroup(root, "alice", "team-b")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")
	_ = AcceptInvitation(root, "bob", "alice/team-a")
	_ = InviteToGroup(root, "alice", "alice/team-b", "bob")

	owned, member, pending, err := ListGroupsForUser(root, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if len(owned) != 0 {
		t.Errorf("bob owns %d groups, want 0", len(owned))
	}
	if !sliceContains(member, "alice/team-a") {
		t.Error("bob should be a member of team-a")
	}
	if !sliceContains(pending, "alice/team-b") {
		t.Error("bob should have pending invite for team-b")
	}
}

// --- GetGroupMembers ---

func TestGetGroupMembers(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")

	members, pending, err := GetGroupMembers(root, "alice", "alice/team-a")
	if err != nil {
		t.Fatal(err)
	}
	if !sliceContains(members, "alice") {
		t.Error("alice should be in members")
	}
	if !sliceContains(pending, "bob") {
		t.Error("bob should be in pending")
	}
}

func TestGetGroupMembersNotMember(t *testing.T) {
	root := tmpRoot(t)
	_ = CreateGroup(root, "alice", "team-a")

	_, _, err := GetGroupMembers(root, "carol", "alice/team-a")
	if err == nil {
		t.Fatal("non-member should not see group members")
	}
}

// --- ParseProjectRef ---

func TestParseProjectRef(t *testing.T) {
	tests := []struct {
		ref         string
		owner       string
		project     string
		isCrossUser bool
	}{
		{"my-app", "", "my-app", false},
		{"alice/my-app", "alice", "my-app", true},
		{"bob/foo-bar", "bob", "foo-bar", true},
	}

	for _, tt := range tests {
		owner, project, cross := ParseProjectRef(tt.ref)
		if owner != tt.owner || project != tt.project || cross != tt.isCrossUser {
			t.Errorf("ParseProjectRef(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tt.ref, owner, project, cross, tt.owner, tt.project, tt.isCrossUser)
		}
	}
}

// --- ProjectPermissions ---

func TestLoadSaveProjectPermissions(t *testing.T) {
	dir := t.TempDir()
	pp := &ProjectPermissions{
		Owner: "alice",
		Grants: []Grant{
			{Group: "alice/team-a", Perms: "r"},
			{Group: "alice/publishers", Perms: "rw"},
		},
	}

	if err := SaveProjectPermissions(dir, pp); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadProjectPermissions(dir)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.Owner != "alice" || len(loaded.Grants) != 2 ||
		loaded.Grants[0] != (Grant{Group: "alice/team-a", Perms: "r"}) ||
		loaded.Grants[1] != (Grant{Group: "alice/publishers", Perms: "rw"}) {
		t.Errorf("loaded permissions don't match: %+v", loaded)
	}
}

func TestLoadProjectPermissionsLegacyFormat(t *testing.T) {
	dir := t.TempDir()
	legacy := `{"owner":"alice","group":"alice/team-a","owner_perms":"rw","group_perms":"r"}`
	if err := os.WriteFile(filepath.Join(dir, ".permissions.json"), []byte(legacy), 0600); err != nil {
		t.Fatal(err)
	}

	loaded, err := LoadProjectPermissions(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Grants) != 1 || loaded.Grants[0] != (Grant{Group: "alice/team-a", Perms: "r"}) {
		t.Errorf("legacy file should normalize into grants, got %+v", loaded)
	}
	if loaded.Group != "" || loaded.GroupPerms != "" {
		t.Errorf("legacy fields should be cleared after load, got %+v", loaded)
	}
}

func TestNormalizePerms(t *testing.T) {
	tests := []struct {
		in, want string
		wantErr  bool
	}{
		{"r", "r", false},
		{"rw", "rw", false},
		{"w", "rw", false}, // r is implied
		{"m", "", true},    // no such permission — only r and w exist
		{"rm", "", true},
		{"", "", true},
		{"x", "", true},
	}
	for _, tt := range tests {
		got, err := NormalizePerms(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("NormalizePerms(%q) = (%q, %v), want (%q, err=%v)", tt.in, got, err, tt.want, tt.wantErr)
		}
	}
}

func TestPermsAllow(t *testing.T) {
	tests := []struct {
		granted, required string
		want              bool
	}{
		{"r", PermRead, true},
		{"r", PermWrite, false},
		{"rw", PermRead, true},
		{"rw", PermWrite, true},
		{"", PermRead, false},
	}
	for _, tt := range tests {
		if got := PermsAllow(tt.granted, tt.required); got != tt.want {
			t.Errorf("PermsAllow(%q, %q) = %v, want %v", tt.granted, tt.required, got, tt.want)
		}
	}
}

func TestLoadProjectPermissionsMissing(t *testing.T) {
	pp, err := LoadProjectPermissions(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if pp != nil {
		t.Error("expected nil for missing .permissions.json")
	}
}

// --- UserRegistry ---

func TestUserRegistry(t *testing.T) {
	reg := NewUserRegistry(map[string]string{
		"alice": "/data/users/alice",
		"bob":   "/data/users/bob",
	})

	if root := reg.LookupRoot("alice"); root != "/data/users/alice" {
		t.Errorf("alice root = %q, want /data/users/alice", root)
	}
	if root := reg.LookupRoot("carol"); root != "" {
		t.Errorf("unknown user root = %q, want empty", root)
	}

	users := reg.AllUsers()
	if len(users) != 2 {
		t.Errorf("AllUsers len = %d, want 2", len(users))
	}
}

func TestUserRegistryNil(t *testing.T) {
	var reg *UserRegistry
	if root := reg.LookupRoot("alice"); root != "" {
		t.Errorf("nil registry root = %q, want empty", root)
	}
	if users := reg.AllUsers(); users != nil {
		t.Errorf("nil registry AllUsers = %v, want nil", users)
	}
}

// --- CheckAccess ---

func TestCheckAccessOwnerAlwaysAllowed(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	// No .permissions.json — owner still has access.
	if err := CheckAccess(root, projectPath, "alice", "alice", PermWrite); err != nil {
		t.Errorf("owner should always have access: %v", err)
	}
}

func TestCheckAccessNoPermissionsFile(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	err := CheckAccess(root, projectPath, "bob", "alice", PermRead)
	if err == nil {
		t.Fatal("non-owner should be denied when no .permissions.json exists")
	}
}

func TestCheckAccessGroupRead(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	// Set up group.
	_ = CreateGroup(root, "alice", "team-a")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")
	_ = AcceptInvitation(root, "bob", "alice/team-a")

	// Share project with read access.
	_ = SaveProjectPermissions(projectPath, &ProjectPermissions{
		Owner:  "alice",
		Grants: []Grant{{Group: "alice/team-a", Perms: PermRead}},
	})

	// Bob can read.
	if err := CheckAccess(root, projectPath, "bob", "alice", PermRead); err != nil {
		t.Errorf("group member should have read access: %v", err)
	}

	// Bob cannot write.
	if err := CheckAccess(root, projectPath, "bob", "alice", PermWrite); err == nil {
		t.Error("group member with read-only should not have write access")
	}
}

func TestCheckAccessMultiGrantUnion(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "team-wiki")

	_ = CreateGroup(root, "alice", "readers")
	_ = CreateGroup(root, "alice", "writers")
	_ = InviteToGroup(root, "alice", "alice/readers", "bob")
	_ = AcceptInvitation(root, "bob", "alice/readers")
	_ = InviteToGroup(root, "alice", "alice/writers", "bob")
	_ = AcceptInvitation(root, "bob", "alice/writers")

	_ = SaveProjectPermissions(projectPath, &ProjectPermissions{
		Owner: "alice",
		Grants: []Grant{
			{Group: "alice/readers", Perms: "r"},
			{Group: "alice/writers", Perms: "rw"},
		},
	})

	// Bob is in both groups: union grants write.
	if err := CheckAccess(root, projectPath, "bob", "alice", PermWrite); err != nil {
		t.Errorf("union of grants should allow writes: %v", err)
	}
	granted, err := GrantedPerms(root, projectPath, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if !PermsAllow(granted, PermWrite) {
		t.Errorf("union perms = %q, want write", granted)
	}
}

func TestCheckAccessGroupRW(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")
	_ = AcceptInvitation(root, "bob", "alice/team-a")

	_ = SaveProjectPermissions(projectPath, &ProjectPermissions{
		Owner:  "alice",
		Grants: []Grant{{Group: "alice/team-a", Perms: PermRW}},
	})

	// Bob can read and write.
	if err := CheckAccess(root, projectPath, "bob", "alice", PermRead); err != nil {
		t.Errorf("group member should have read access: %v", err)
	}
	if err := CheckAccess(root, projectPath, "bob", "alice", PermWrite); err != nil {
		t.Errorf("group member with rw should have write access: %v", err)
	}
}

func TestCheckAccessNonMember(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")

	_ = SaveProjectPermissions(projectPath, &ProjectPermissions{
		Owner:  "alice",
		Grants: []Grant{{Group: "alice/team-a", Perms: PermRead}},
	})

	// Carol is not in the group.
	if err := CheckAccess(root, projectPath, "carol", "alice", PermRead); err == nil {
		t.Error("non-member should be denied")
	}
}

func TestCheckAccessPendingNotMember(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")
	// Bob has NOT accepted.

	_ = SaveProjectPermissions(projectPath, &ProjectPermissions{
		Owner:  "alice",
		Grants: []Grant{{Group: "alice/team-a", Perms: PermRead}},
	})

	if err := CheckAccess(root, projectPath, "bob", "alice", PermRead); err == nil {
		t.Error("pending user should not have access")
	}
}

// --- ShareProject / UnshareProject ---

func TestShareProject(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")

	if err := ShareProject(root, projectPath, "alice", "alice", "alice/team-a", PermRead); err != nil {
		t.Fatal(err)
	}

	pp, err := LoadProjectPermissions(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(pp.Grants) != 1 || pp.Grants[0] != (Grant{Group: "alice/team-a", Perms: PermRead}) {
		t.Errorf("unexpected permissions: %+v", pp)
	}

	// A second grant on the same project coexists; re-sharing the same
	// group updates its perms in place.
	_ = CreateGroup(root, "alice", "publishers")
	if err := ShareProject(root, projectPath, "alice", "alice", "alice/publishers", "w"); err != nil {
		t.Fatal(err)
	}
	if err := ShareProject(root, projectPath, "alice", "alice", "alice/team-a", "rw"); err != nil {
		t.Fatal(err)
	}
	pp, _ = LoadProjectPermissions(projectPath)
	if len(pp.Grants) != 2 ||
		pp.Grants[0] != (Grant{Group: "alice/team-a", Perms: "rw"}) ||
		pp.Grants[1] != (Grant{Group: "alice/publishers", Perms: "rw"}) {
		t.Errorf("multi-grant upsert wrong: %+v", pp.Grants)
	}
}

func TestShareProjectNotOwner(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")
	_ = InviteToGroup(root, "alice", "alice/team-a", "bob")
	_ = AcceptInvitation(root, "bob", "alice/team-a")

	err := ShareProject(root, projectPath, "bob", "alice", "alice/team-a", PermRead)
	if err == nil {
		t.Fatal("non-owner should not be able to share")
	}
}

func TestUnshareProject(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")

	_ = CreateGroup(root, "alice", "team-a")
	_ = CreateGroup(root, "alice", "publishers")
	_ = ShareProject(root, projectPath, "alice", "alice", "alice/team-a", PermRead)
	_ = ShareProject(root, projectPath, "alice", "alice", "alice/publishers", "rw")

	// Remove one grant by group; the other survives.
	if err := UnshareProject(projectPath, "alice", "alice", "alice/team-a"); err != nil {
		t.Fatal(err)
	}
	pp, err := LoadProjectPermissions(projectPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(pp.Grants) != 1 || pp.Grants[0].Group != "alice/publishers" {
		t.Errorf("expected only the publishers grant to survive, got %+v", pp.Grants)
	}

	// Empty group removes everything.
	if err := UnshareProject(projectPath, "alice", "alice", ""); err != nil {
		t.Fatal(err)
	}
	pp, _ = LoadProjectPermissions(projectPath)
	if len(pp.Grants) != 0 {
		t.Errorf("grants should be empty after unshare-all, got %+v", pp.Grants)
	}
}

// --- ValidateGroupName ---

func TestValidateGroupName(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"alice/team-a", false},
		{"alice/a", false},
		{"alice/my-team-123", false},
		{"alice/", true},
		{"/team", true},
		{"team", true},
		{"alice/UPPER", true},
		{"alice/-bad", true},
		{"alice/bad-", true},
		{"alice/has space", true},
	}

	for _, tt := range tests {
		_, _, err := ValidateGroupName(tt.name)
		if (err != nil) != tt.wantErr {
			t.Errorf("ValidateGroupName(%q) error = %v, wantErr %v", tt.name, err, tt.wantErr)
		}
	}
}

// --- Concurrent group writes ---

func TestConcurrentGroupWrites(t *testing.T) {
	root := tmpRoot(t)

	var wg sync.WaitGroup
	errs := make([]error, 10)

	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			errs[idx] = CreateGroup(root, "alice", fmt.Sprintf("team-%d", idx))
		}(i)
	}
	wg.Wait()

	// All should succeed (different group names).
	for i, err := range errs {
		if err != nil {
			t.Errorf("group %d creation failed: %v", i, err)
		}
	}

	// Verify all 10 exist.
	for i := 0; i < 10; i++ {
		ok, err := IsGroupMember(root, "alice", fmt.Sprintf("alice/team-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			t.Errorf("alice should be member of team-%d", i)
		}
	}
}

// Concurrent ShareProject calls on the same project must not lose a
// grant: the multi-grant model has independent group grants coexist, so
// two simultaneous shares each doing load-modify-save must both survive
// (the per-project flock serializes them).
func TestShareProjectConcurrentGrantsNoLostUpdate(t *testing.T) {
	root := tmpRoot(t)
	proj := mkProject(t, root, "myproj")
	for _, g := range []string{"team-a", "team-b", "team-c", "team-d"} {
		if err := CreateGroup(root, "alice", g); err != nil {
			t.Fatal(err)
		}
	}

	var wg sync.WaitGroup
	for _, g := range []string{"alice/team-a", "alice/team-b", "alice/team-c", "alice/team-d"} {
		wg.Add(1)
		go func(group string) {
			defer wg.Done()
			if err := ShareProject(root, proj, "alice", "alice", group, "r"); err != nil {
				t.Errorf("ShareProject(%s): %v", group, err)
			}
		}(g)
	}
	wg.Wait()

	pp, err := LoadProjectPermissions(proj)
	if err != nil {
		t.Fatal(err)
	}
	if len(pp.Grants) != 4 {
		t.Fatalf("concurrent shares lost a grant: got %d, want 4 (%+v)", len(pp.Grants), pp.Grants)
	}
}

// The read-only refusal is detected across the wire by its message, so
// it must survive being flattened to text and must not match other
// permission failures.
func TestReadOnlyRefusalContract(t *testing.T) {
	ro := ReadOnlyError("r")
	if !errors.Is(ro, ErrPermissionDenied) || !IsReadOnlyRefusal(ro) {
		t.Fatalf("ReadOnlyError(%q) = %v: not recognized as a read-only refusal", "r", ro)
	}
	wire := errors.New("remotedb: remove_membership returned error: " + ro.Error())
	if !IsReadOnlyRefusal(wire) {
		t.Errorf("read-only refusal not recognized after crossing the wire as text: %v", wire)
	}
	for _, other := range []error{
		fmt.Errorf("%w: not a member of any group with access to this project", ErrPermissionDenied),
		fmt.Errorf("%w: unknown user %q", ErrPermissionDenied, "alice"),
		errors.New("connection refused"),
		nil,
	} {
		if IsReadOnlyRefusal(other) {
			t.Errorf("IsReadOnlyRefusal(%v) = true, want false", other)
		}
	}
}

// The owner can name their own group without the owner/ prefix, as
// they did to create it; anyone else's bare name says how to name it.
func TestGroupBareNameIsTheCallersOwn(t *testing.T) {
	root := tmpRoot(t)
	if err := CreateGroup(root, "alice", "rteam"); err != nil {
		t.Fatal(err)
	}
	if err := InviteToGroup(root, "alice", "rteam", "bob"); err != nil {
		t.Fatalf("invite by bare name: %v", err)
	}
	members, pending, err := GetGroupMembers(root, "alice", "rteam")
	if err != nil || len(members) != 1 || len(pending) != 1 || pending[0] != "bob" {
		t.Fatalf("members by bare name = %v %v %v", members, pending, err)
	}
	err = AcceptInvitation(root, "bob", "rteam")
	if !errors.Is(err, ErrGroupNotFound) || !strings.Contains(err.Error(), "owner/name") {
		t.Fatalf("accepting by a bare name should say to use owner/name: %v", err)
	}
	if err := AcceptInvitation(root, "bob", "alice/rteam"); err != nil {
		t.Fatal(err)
	}
	if err := DeleteGroup(root, "alice", "rteam", nil); err != nil {
		t.Fatalf("delete by bare name: %v", err)
	}
}

// Every bare-name miss says to use owner/name: the owner's own missing
// group, and a member naming someone else's group bare.
func TestGroupBareNameMissSaysOwnerName(t *testing.T) {
	root := tmpRoot(t)
	if err := CreateGroup(root, "alice", "rteam"); err != nil {
		t.Fatal(err)
	}
	_ = InviteToGroup(root, "alice", "rteam", "bob")
	_ = AcceptInvitation(root, "bob", "alice/rteam")
	for name, err := range map[string]error{
		"owner, no such group": func() error { _, _, err := GetGroupMembers(root, "alice", "nosuch"); return err }(),
		"member, bare name":    func() error { _, _, err := GetGroupMembers(root, "bob", "rteam"); return err }(),
		"invite, no such":      InviteToGroup(root, "alice", "nosuch", "carol"),
		"delete, no such":      DeleteGroup(root, "alice", "nosuch", nil),
	} {
		if !errors.Is(err, ErrGroupNotFound) || !strings.Contains(err.Error(), "owner/name") {
			t.Errorf("%s: %v; want group not found, naming owner/name", name, err)
		}
	}
}

// project share takes the owner's bare group name, as invite and
// members do, and records the full owner/name.
func TestShareProjectBareGroupName(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")
	if err := CreateGroup(root, "alice", "rteam"); err != nil {
		t.Fatal(err)
	}
	if err := ShareProject(root, projectPath, "alice", "alice", "rteam", PermRead); err != nil {
		t.Fatalf("share by bare name: %v", err)
	}
	pp, err := LoadProjectPermissions(projectPath)
	if err != nil || len(pp.Grants) != 1 || pp.Grants[0].Group != "alice/rteam" {
		t.Errorf("grants = %+v (%v), want alice/rteam", pp, err)
	}
	err = ShareProject(root, projectPath, "alice", "alice", "nosuch", PermRead)
	if !errors.Is(err, ErrGroupNotFound) || !strings.Contains(err.Error(), "owner/name") {
		t.Errorf("share with a missing bare group: %v", err)
	}
}

// project unshare takes the same bare group name project share does.
func TestUnshareProjectBareGroupName(t *testing.T) {
	root := tmpRoot(t)
	projectPath := mkProject(t, root, "my-app")
	if err := CreateGroup(root, "alice", "rteam"); err != nil {
		t.Fatal(err)
	}
	if err := ShareProject(root, projectPath, "alice", "alice", "rteam", PermRead); err != nil {
		t.Fatal(err)
	}
	if err := UnshareProject(projectPath, "alice", "alice", "rteam"); err != nil {
		t.Fatalf("unshare by bare name: %v", err)
	}
	pp, _ := LoadProjectPermissions(projectPath)
	if pp != nil && len(pp.Grants) != 0 {
		t.Errorf("grant left after unshare: %+v", pp.Grants)
	}
	if err := UnshareProject(projectPath, "alice", "alice", "rteam"); err == nil || !strings.Contains(err.Error(), `"alice/rteam"`) {
		t.Errorf("a second unshare should name the resolved group: %v", err)
	}
}
