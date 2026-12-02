package orgs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func newStore(t *testing.T) *Store {
	t.Helper()
	t.Setenv("SHMEM_ORG_SLUG", "")
	t.Setenv("SHMEM_ORG_NAME", "")
	return Open(t.TempDir())
}

func mustOrg(t *testing.T, s *Store, account, wantSlug string, wantRole Role) {
	t.Helper()
	slug, role, err := s.OrgOf(account)
	if err != nil {
		t.Fatal(err)
	}
	if slug != wantSlug || role != wantRole {
		t.Fatalf("%s is %s in %s, want %s in %s", account, role, slug, wantRole, wantSlug)
	}
}

// A server nobody set up has one organization, and everyone is in it.
func TestDefaultOrgHoldsEveryone(t *testing.T) {
	s := newStore(t)
	mustOrg(t, s, "alice", DefaultSlug, RoleMember)
	mustOrg(t, s, "someone-never-seen", DefaultSlug, RoleMember)
	if _, err := os.Stat(filepath.Join(s.root, "orgs.json")); !os.IsNotExist(err) {
		t.Fatalf("reading must not create orgs.json: %v", err)
	}
	slugs, err := s.Slugs()
	if err != nil || len(slugs) != 1 || slugs[0] != DefaultSlug {
		t.Fatalf("slugs = %v, %v", slugs, err)
	}
}

func TestDefaultSlugFromEnvOnlyAtFirstStart(t *testing.T) {
	s := newStore(t)
	t.Setenv("SHMEM_ORG_SLUG", "acme")
	if def, _ := s.Default(); def != "acme" {
		t.Fatalf("default = %q, want acme", def)
	}
	// Once written, the file decides, whatever the variable says later.
	if err := s.SetRole("acme", "", "alice", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_ORG_SLUG", "other")
	if def, _ := s.Default(); def != "acme" {
		t.Fatalf("default changed to %q after the file was written", def)
	}
}

func TestCreateMovesCreatorAndMakesThemAdmin(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "Acme Inc", "alice", nil); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, s, "alice", "acme", RoleAdmin)
	mustOrg(t, s, "bob", DefaultSlug, RoleMember)
	if err := s.Create("acme", "", "bob", nil); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate slug: %v", err)
	}
	for _, bad := range []string{"Acme", "a b", "-x", "", "admins"} {
		if err := s.Create(bad, "", "bob", nil); !errors.Is(err, ErrInvalidSlug) {
			t.Errorf("slug %q: %v, want ErrInvalidSlug", bad, err)
		}
	}
	taken := func(n string) bool { return n == "carol" }
	if err := s.Create("carol", "", "bob", taken); !errors.Is(err, ErrExists) {
		t.Fatalf("slug matching an account: %v", err)
	}
	mustOrg(t, s, "bob", DefaultSlug, RoleMember)
}

func TestInviteAcceptDecline(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Invite("acme", "bob", "carol@example.com", RoleMember, nil); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("non-member inviting: %v", err)
	}
	if err := s.Invite("acme", "alice", "Carol@Example.com", RoleMember, nil); err != nil {
		t.Fatal(err)
	}
	// The address matches the account's sign-in email, whatever its case.
	invs, err := s.InvitesFor("carol", "carol@example.com")
	if err != nil || len(invs) != 1 || invs[0].Org != "acme" {
		t.Fatalf("invites = %+v, %v", invs, err)
	}
	if invs, _ := s.InvitesFor("dave"); len(invs) != 0 {
		t.Fatalf("dave sees someone else's invite: %+v", invs)
	}
	if err := s.Accept("acme", "dave", nil); !errors.Is(err, ErrNoInvite) {
		t.Fatalf("uninvited accept: %v", err)
	}
	if err := s.Accept("acme", "carol", []string{"carol@example.com"}); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, s, "carol", "acme", RoleMember)
	if invs, _ := s.InvitesFor("carol", "carol@example.com"); len(invs) != 0 {
		t.Fatalf("invite survived acceptance: %+v", invs)
	}
	// Inviting a member again is refused, by id or by email.
	emails := func(a string) []string {
		if a == "carol" {
			return []string{"carol@example.com"}
		}
		return nil
	}
	if err := s.Invite("acme", "alice", "carol@example.com", RoleMember, emails); !errors.Is(err, ErrAlreadyMember) {
		t.Fatalf("inviting a member: %v", err)
	}
	// An invitation as admin lands as admin; declining drops it.
	if err := s.Invite("acme", "alice", "dave", RoleAdmin, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Invite("acme", "alice", "erin", RoleMember, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Decline("acme", "erin", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Accept("acme", "erin", nil); !errors.Is(err, ErrNoInvite) {
		t.Fatalf("accept after decline: %v", err)
	}
	if err := s.Accept("acme", "dave", nil); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, s, "dave", "acme", RoleAdmin)
	if err := s.CancelInvite("acme", "alice", "nobody"); !errors.Is(err, ErrNoInvite) {
		t.Fatalf("cancel missing invite: %v", err)
	}
	// Nobody is invited to the default organization.
	if err := s.SetRole(DefaultSlug, "", "zed", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	if err := s.Invite(DefaultSlug, "zed", "x@example.com", RoleMember, nil); !errors.Is(err, ErrDefaultOrg) {
		t.Fatalf("invite to default: %v", err)
	}
}

func TestRolesAndTheLastAdmin(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Invite("acme", "alice", "bob", RoleMember, nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Accept("acme", "bob", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole("acme", "bob", "alice", RoleMember); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("member changing a role: %v", err)
	}
	if err := s.SetRole("acme", "alice", "alice", RoleMember); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("demoting the last admin: %v", err)
	}
	if _, err := s.Leave("alice"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last admin leaving: %v", err)
	}
	if err := s.SetRole("acme", "alice", "stranger", RoleAdmin); !errors.Is(err, ErrNotMember) {
		t.Fatalf("role for a non-member: %v", err)
	}
	if err := s.SetRole("acme", "alice", "bob", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	// With a second admin, the first can step down, and either can
	// remove the other.
	if err := s.SetRole("acme", "bob", "alice", RoleMember); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("acme", "alice", "bob"); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("member removing: %v", err)
	}
	if err := s.Remove("acme", "bob", "bob"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("last admin removing themselves: %v", err)
	}
	if err := s.Remove("acme", "bob", "alice"); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, s, "alice", DefaultSlug, RoleMember)
	if err := s.Remove("acme", "bob", "alice"); !errors.Is(err, ErrNotMember) {
		t.Fatalf("removing a non-member: %v", err)
	}
	// The default organization: nobody leaves it or is removed from it.
	if _, err := s.Leave("alice"); !errors.Is(err, ErrDefaultOrg) {
		t.Fatalf("leaving the default: %v", err)
	}
	if err := s.Remove(DefaultSlug, "", "alice"); !errors.Is(err, ErrDefaultOrg) {
		t.Fatalf("removing from the default: %v", err)
	}
}

func TestDefaultOrgAdminsAndMembers(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetRole(DefaultSlug, "", "bob", RoleAdmin); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, s, "bob", DefaultSlug, RoleAdmin)
	members, err := s.Members(DefaultSlug, []string{"alice", "bob", "carol"})
	if err != nil {
		t.Fatal(err)
	}
	if len(members) != 2 || members["bob"] != RoleAdmin || members["carol"] != RoleMember {
		t.Fatalf("default members = %v", members)
	}
	if _, in := members["alice"]; in {
		t.Fatal("an account in another organization is listed in the default")
	}
	// Its sole admin can still move on: the operator names its admins.
	if err := s.Create("beta", "", "bob", nil); err != nil {
		t.Fatalf("default org's only admin creating an organization: %v", err)
	}
	mustOrg(t, s, "bob", "beta", RoleAdmin)
	if o, _ := s.Get(DefaultSlug); len(o.Admins()) != 0 {
		t.Fatalf("bob still listed as a default admin: %v", o.Admins())
	}
}

func TestPlaceAndIDPOrg(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Create("beta", "", "zed", nil); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIDPOrg("acme", "org_123"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetIDPOrg("beta", "org_123"); !errors.Is(err, ErrExists) {
		t.Fatalf("one provider id mapped twice: %v", err)
	}
	if slug, ok := s.ByIDPOrg("org_123"); !ok || slug != "acme" {
		t.Fatalf("ByIDPOrg = %q, %v", slug, ok)
	}
	if _, ok := s.ByIDPOrg(""); ok {
		t.Fatal("the empty id maps to an organization")
	}
	moved, err := s.Place("acme", "bob")
	if err != nil || !moved {
		t.Fatalf("place: %v, %v", moved, err)
	}
	mustOrg(t, s, "bob", "acme", RoleMember)
	if moved, _ := s.Place("acme", "bob"); moved {
		t.Fatal("placing a member reports a move")
	}
	if moved, err := s.Place(DefaultSlug, "bob"); err != nil || !moved {
		t.Fatalf("place back in default: %v, %v", moved, err)
	}
	mustOrg(t, s, "bob", DefaultSlug, RoleMember)
	if _, err := s.Place(DefaultSlug, "alice"); !errors.Is(err, ErrLastAdmin) {
		t.Fatalf("placing a last admin elsewhere: %v", err)
	}
}

func TestSettingsAndRedirects(t *testing.T) {
	s := newStore(t)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	o, _ := s.Get("acme")
	if !o.Settings.MembersCreateProjects() {
		t.Fatal("members create projects by default")
	}
	off := false
	set := func(st *Settings) error { st.MemberCreateProjects = &off; return nil }
	if err := s.SetSettings("acme", "bob", set); !errors.Is(err, ErrNotAdmin) {
		t.Fatalf("non-admin changing settings: %v", err)
	}
	if err := s.SetSettings("acme", "alice", set); err != nil {
		t.Fatal(err)
	}
	if o, _ := s.Get("acme"); o.Settings.MembersCreateProjects() {
		t.Fatal("setting did not stick")
	}
	if err := s.AddRedirect("alice/team", "acme/team"); err != nil {
		t.Fatal(err)
	}
	if to, ok := s.Redirect("alice/team"); !ok || to != "acme/team" {
		t.Fatalf("redirect = %q, %v", to, ok)
	}
	if _, ok := s.Redirect("alice/other"); ok {
		t.Fatal("redirect for a project that never moved")
	}
}

// A second Store on the same root sees the first's writes: the cache
// follows the file.
func TestCacheFollowsFile(t *testing.T) {
	s := newStore(t)
	other := Open(s.root)
	mustOrg(t, other, "alice", DefaultSlug, RoleMember)
	if err := s.Create("acme", "", "alice", nil); err != nil {
		t.Fatal(err)
	}
	mustOrg(t, other, "alice", "acme", RoleAdmin)
}
