package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/orgs"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth"
)

// orgServer is a multi-user server over real HTTP, with one keys.json
// token per account, so the organization tools run with their auth and
// middleware as deployed.
type orgServer struct {
	t    *testing.T
	root string
	url  string
}

type bearerRT struct{ token string }

func (b bearerRT) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func newOrgServer(t *testing.T, multi bool, users ...string) *orgServer {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ORG_SLUG", "")
	t.Setenv("SHMEM_ORG_NAME", "")
	t.Setenv("SHMEM_SWEEP", "off")
	root := t.TempDir()
	keys := map[string]map[string]string{}
	for _, u := range users {
		keys["token-"+u] = map[string]string{"user": u, "agent": "test", "root": filepath.Join(root, "users", u)}
	}
	data, _ := json.Marshal(map[string]any{"keys": keys})
	keysFile := filepath.Join(root, "keys.json")
	if err := os.WriteFile(keysFile, data, 0600); err != nil {
		t.Fatal(err)
	}
	SetServerRoot(root)
	SetMultiOrg(multi)
	ctx, cancel := context.WithCancel(context.Background())
	h := NewHTTPHandler(ctx, NewServer(newTestLLM(), "test", true), "streamable-http", "", keysFile, "test")
	srv := httptest.NewServer(h)
	t.Cleanup(func() {
		srv.Close()
		cancel()
		SetMultiOrg(false)
		SetOrgDirectory(nil)
		SetServerRoot("")
		userRegistry.Store(nil)
	})
	return &orgServer{t: t, root: root, url: srv.URL}
}

// call runs a tool as user and returns its text; a tool error is
// returned as an error carrying that text.
func (s *orgServer) call(user, tool string, args map[string]any) (string, error) {
	s.t.Helper()
	ctx := context.Background()
	client := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	cs, err := client.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:   s.url,
		HTTPClient: &http.Client{Transport: bearerRT{"token-" + user}},
	}, nil)
	if err != nil {
		s.t.Fatalf("connect as %s: %v", user, err)
	}
	defer cs.Close()
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
			b.WriteString("\n")
		}
	}
	text := strings.TrimSpace(b.String())
	if res.IsError {
		return "", errors.New(text)
	}
	return text, nil
}

func (s *orgServer) ok(user, tool string, args map[string]any) string {
	s.t.Helper()
	out, err := s.call(user, tool, args)
	if err != nil {
		s.t.Fatalf("%s as %s: %v", tool, user, err)
	}
	return out
}

// refused asserts the call fails with a message containing want.
func (s *orgServer) refused(user, tool string, args map[string]any, want string) {
	s.t.Helper()
	out, err := s.call(user, tool, args)
	if err == nil {
		s.t.Fatalf("%s as %s succeeded, want refusal containing %q: %s", tool, user, want, out)
	}
	if !strings.Contains(err.Error(), want) {
		s.t.Fatalf("%s as %s: %v, want it to contain %q", tool, user, err, want)
	}
}

// share places a new fact in project as user, as a sharing client does,
// and returns the fact's id.
func (s *orgServer) share(user, project, content string) string {
	s.t.Helper()
	id := string(types.NewFactID())
	s.ok(user, "add_membership", map[string]any{
		"fact_id": id, "project": project,
		"fact": map[string]any{"content": content, "source": "user", "caller_user": user, "owner_user": user},
	})
	return id
}

// acme builds the usual fixture: alice creates acme and invites bob,
// who accepts.
func (s *orgServer) acme() {
	s.t.Helper()
	s.ok("alice", "create_org", map[string]any{"slug": "acme", "name": "Acme Inc"})
	s.ok("alice", "invite_to_org", map[string]any{"email": "bob"})
	s.ok("bob", "accept_org_invitation", map[string]any{"org": "acme"})
}

func hasAll(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Fatalf("missing %q in:\n%s", w, got)
		}
	}
}

func hasNone(t *testing.T, got string, nots ...string) {
	t.Helper()
	for _, n := range nots {
		if strings.Contains(got, n) {
			t.Fatalf("unexpected %q in:\n%s", n, got)
		}
	}
}

// A server nobody set up organizations on works as before: everyone is
// in the default organization and shares with each other.
func TestOrgDefaultHoldsEveryoneAndSharingStillWorks(t *testing.T) {
	s := newOrgServer(t, false, "alice", "bob")
	status := s.ok("alice", "org_status", nil)
	hasAll(t, status, "(default)", "Your role: member", "default organization")
	hasNone(t, status, "Members (", "bob")

	s.ok("alice", "create_project", map[string]any{"name": "team"})
	s.ok("alice", "create_group", map[string]any{"name": "g"})
	s.ok("alice", "invite_to_group", map[string]any{"group": "g", "user": "bob"})
	s.ok("bob", "accept_invitation", map[string]any{"group": "alice/g"})
	s.ok("alice", "share_project", map[string]any{"project": "team", "group": "g", "permission": "rw"})
	hasAll(t, s.ok("bob", "list_shared_projects", nil), "alice/team (group=alice/g, perms=rw)")
	id := s.share("bob", "alice/team", "bob's note for the team")
	out := s.ok("alice", "get_facts", map[string]any{"fact_ids": []string{id}})
	hasAll(t, out, "Returned 1 facts")

	// The standard build has one organization.
	s.refused("alice", "create_org", map[string]any{"slug": "acme"}, "single organization")
	s.refused("alice", "leave_org", nil, "default organization")
	s.refused("alice", "invite_to_org", map[string]any{"email": "bob"}, "only an organization admin")
}

func TestOrgCreateInviteAcceptAndRoles(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol", "dave")

	// Slugs that would collide or mislead are refused.
	s.refused("alice", "create_org", map[string]any{"slug": "bob"}, "already an account")
	s.refused("alice", "create_org", map[string]any{"slug": "Not Valid"}, "invalid organization name")
	s.ok("alice", "create_org", map[string]any{"slug": "acme", "name": "Acme Inc"})
	s.refused("carol", "create_org", map[string]any{"slug": "acme"}, "already exists")
	s.refused("alice", "create_org", map[string]any{"slug": "second"}, "leave it")

	// Only admins invite; the invitee is told once, then it stays listed.
	s.refused("bob", "invite_to_org", map[string]any{"email": "carol"}, "only an organization admin")
	s.refused("alice", "invite_to_org", map[string]any{"email": "bob", "role": "owner"}, "unknown role")
	s.ok("alice", "invite_to_org", map[string]any{"email": "bob"})
	first := s.ok("bob", "whoami", nil)
	hasAll(t, first, "NOTICE for the user", "Acme Inc", "accept_org_invitation")
	hasNone(t, s.ok("bob", "whoami", nil), "NOTICE")
	hasAll(t, s.ok("bob", "org_status", nil), "Invitations waiting for you", "organization acme")
	hasNone(t, s.ok("carol", "whoami", nil), "NOTICE")

	// Nobody joins without an invitation, and a missing organization
	// answers the same as one that never invited you.
	s.refused("carol", "accept_org_invitation", map[string]any{"org": "acme"}, "no pending invitation")
	s.refused("carol", "accept_org_invitation", map[string]any{"org": "nope"}, "no pending invitation")
	hasAll(t, s.ok("bob", "accept_org_invitation", map[string]any{"org": "acme"}), "Joined Acme Inc", "cannot see your private memory")

	status := s.ok("bob", "org_status", nil)
	hasAll(t, status, "Organization: Acme Inc (acme)", "Your role: member", "Members (2)", "alice  admin", "bob  member")
	hasNone(t, status, "Invitations sent", "Settings")
	s.refused("alice", "invite_to_org", map[string]any{"email": "bob"}, "already a member")

	// Declining and withdrawing.
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol", "role": "admin"})
	hasAll(t, s.ok("alice", "org_status", nil), "Invitations sent", "carol  admin")
	s.ok("carol", "decline_org_invitation", map[string]any{"org": "acme"})
	s.refused("carol", "accept_org_invitation", map[string]any{"org": "acme"}, "no pending invitation")
	s.ok("alice", "invite_to_org", map[string]any{"email": "dave"})
	s.refused("bob", "cancel_org_invitation", map[string]any{"email": "dave"}, "only an organization admin")
	s.ok("alice", "cancel_org_invitation", map[string]any{"email": "dave"})
	s.refused("dave", "accept_org_invitation", map[string]any{"org": "acme"}, "no pending invitation")

	// Roles: admins change them, and the last admin is kept.
	s.refused("bob", "set_org_role", map[string]any{"account": "alice", "role": "member"}, "only an organization admin")
	s.refused("alice", "set_org_role", map[string]any{"account": "alice", "role": "member"}, "at least one admin")
	s.refused("alice", "leave_org", nil, "at least one admin")
	s.refused("alice", "set_org_role", map[string]any{"account": "carol", "role": "admin"}, "not in acme")
	s.refused("alice", "set_org_role", map[string]any{"account": "bob"}, "role")
	s.ok("alice", "set_org_role", map[string]any{"account": "bob", "role": "admin"})
	s.ok("bob", "set_org_role", map[string]any{"account": "alice", "role": "member"})
	hasAll(t, s.ok("alice", "org_status", nil), "Your role: member")
	s.ok("alice", "leave_org", nil)
	hasAll(t, s.ok("alice", "org_status", nil), "(default)")
	s.refused("bob", "remove_org_member", map[string]any{"account": "bob"}, "leave_org")
}

// Sharing never crosses an organization: not by a group invitation, not
// by an old grant, not by naming a project.
func TestOrgBoundary(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol")
	s.acme()

	// carol is in the default organization.
	s.ok("alice", "create_group", map[string]any{"name": "eng"})
	s.refused("alice", "invite_to_group", map[string]any{"group": "eng", "user": "carol"}, "sharing stays inside one organization")
	s.ok("carol", "create_group", map[string]any{"name": "pals"})
	s.refused("carol", "invite_to_group", map[string]any{"group": "pals", "user": "bob"}, "sharing stays inside one organization")

	// An invitation made while both were in one organization cannot be
	// accepted from another.
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol"})
	s.ok("carol", "delete_group", map[string]any{"group": "pals"})
	s.ok("carol", "accept_org_invitation", map[string]any{"org": "acme"})
	s.ok("alice", "invite_to_group", map[string]any{"group": "eng", "user": "carol"})
	s.ok("alice", "remove_org_member", map[string]any{"account": "carol"})
	s.refused("carol", "accept_invitation", map[string]any{"group": "alice/eng"}, "no pending invitation")

	// A grant left on disk from before does not reach across either.
	s.ok("alice", "create_project", map[string]any{"name": "plans"})
	s.ok("alice", "share_project", map[string]any{"project": "plans", "group": "eng", "permission": "rw"})
	gf := filepath.Join(s.root, "groups.json")
	data, err := os.ReadFile(gf)
	if err != nil {
		t.Fatal(err)
	}
	var parsed permissions.GroupsFile
	if err := json.Unmarshal(data, &parsed); err != nil {
		t.Fatal(err)
	}
	parsed.Groups["alice/eng"].Members = append(parsed.Groups["alice/eng"].Members, "carol")
	forged, _ := json.Marshal(parsed)
	if err := os.WriteFile(gf, forged, 0600); err != nil {
		t.Fatal(err)
	}
	s.refused("carol", "list_memberships_since", map[string]any{"since": "2000-01-01T00:00:00Z", "project": "alice/plans"}, "another organization")
	s.refused("carol", "add_membership", map[string]any{
		"fact_id": string(types.NewFactID()), "project": "alice/plans",
		"fact": map[string]any{"content": "x", "caller_user": "carol", "owner_user": "carol"},
	}, "another organization")
}

// Changing organization means leaving the groups shared with the old
// one first; an admin's removal cuts them.
func TestOrgMoveNeedsCleanGroups(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol", "dave")
	// bob and carol share a group in the default organization.
	s.ok("bob", "create_group", map[string]any{"name": "old"})
	s.ok("bob", "invite_to_group", map[string]any{"group": "old", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "bob/old"})

	s.ok("alice", "create_org", map[string]any{"slug": "acme"})
	s.ok("alice", "invite_to_org", map[string]any{"email": "bob"})
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol"})
	s.refused("bob", "accept_org_invitation", map[string]any{"org": "acme"}, "remove everyone else from bob/old")
	s.refused("carol", "accept_org_invitation", map[string]any{"org": "acme"}, "leave bob/old")
	s.refused("carol", "create_org", map[string]any{"slug": "mine"}, "leave bob/old")

	s.ok("carol", "leave_group", map[string]any{"group": "bob/old"})
	s.ok("carol", "accept_org_invitation", map[string]any{"org": "acme"})
	s.ok("bob", "accept_org_invitation", map[string]any{"org": "acme"})

	// Inside acme, bob and carol share again; removing bob cuts it.
	s.ok("bob", "invite_to_group", map[string]any{"group": "old", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "bob/old"})
	s.refused("bob", "leave_org", nil, "remove everyone else from bob/old")
	s.ok("bob", "create_org_project", map[string]any{"name": "bobs", "group": "old"})
	out := s.ok("alice", "remove_org_member", map[string]any{"account": "bob"})
	hasAll(t, out, "Removed bob from acme", "bob/old", "only admins can reach them", "acme/bobs")
	// Rejoining does not hand the project back: the grant went with him.
	s.ok("alice", "invite_to_org", map[string]any{"email": "bob"})
	s.ok("bob", "accept_org_invitation", map[string]any{"org": "acme"})
	hasNone(t, s.ok("bob", "list_shared_projects", nil), "acme/bobs")
	s.refused("bob", "list_memberships_since", map[string]any{"since": "2000-01-01T00:00:00Z", "project": "acme/bobs"}, "no project")
	s.ok("alice", "remove_org_member", map[string]any{"account": "bob"})
	hasAll(t, s.ok("bob", "org_status", nil), "(default)")
	hasAll(t, s.ok("bob", "members_of_group", map[string]any{"group": "old"}), "bob")
	hasNone(t, s.ok("bob", "members_of_group", map[string]any{"group": "old"}), "carol")
	hasNone(t, s.ok("carol", "list_groups", nil), "bob/old")
}

func TestOrgProjects(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol", "dave")
	s.acme()
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol"})
	s.ok("carol", "accept_org_invitation", map[string]any{"org": "acme"})

	// A member's project comes with a group of theirs; an admin's needs none.
	out := s.ok("bob", "create_org_project", map[string]any{"name": "eng-memory", "description": "what eng learned"})
	hasAll(t, out, "Created acme/eng-memory", "Granted rw to bob/eng-memory", "a new group of yours")
	s.refused("bob", "create_org_project", map[string]any{"name": "eng-memory"}, "already exists")
	hasAll(t, s.ok("alice", "create_org_project", map[string]any{"name": "leads"}), "Its admins can read and write it")

	// Who sees what: bob through his group, alice as admin, carol and
	// dave nothing. A project you cannot reach looks like no project.
	hasAll(t, s.ok("bob", "list_shared_projects", nil), "acme/eng-memory (group=bob/eng-memory, perms=rw)")
	hasAll(t, s.ok("bob", "list_shared_projects", nil), "acme/eng-memory (group=acme/admins, perms=rw, held by the organization's admins)")
	hasNone(t, s.ok("bob", "list_shared_projects", nil), "acme/leads")
	adminList := s.ok("alice", "list_shared_projects", nil)
	hasAll(t, adminList, "acme/eng-memory (group=acme/admins, perms=rw)", "acme/leads (group=acme/admins, perms=rw)")
	hasAll(t, s.ok("carol", "list_shared_projects", nil), "No projects shared with you")
	hasAll(t, s.ok("bob", "list_projects", nil), "Organization projects you can reach", "acme/eng-memory (rw)")
	hasAll(t, s.ok("alice", "members_of_group", map[string]any{"group": "acme/admins"}), "alice")
	for _, who := range []string{"carol", "dave"} {
		s.refused(who, "list_memberships_since", map[string]any{"since": "2000-01-01T00:00:00Z", "project": "acme/eng-memory"}, "no project")
		s.refused(who, "list_memberships_since", map[string]any{"since": "2000-01-01T00:00:00Z", "project": "acme/nothing-here"}, "no project")
	}

	// bob shares in; alice (admin) and bob read it; a read-only group
	// can read but not write.
	id := s.share("bob", "acme/eng-memory", "the deploy script needs the staging flag")
	hasAll(t, s.ok("alice", "get_facts", map[string]any{"fact_ids": []string{id}, "project": "acme/eng-memory"}), "Returned 1 facts")
	s.ok("bob", "invite_to_group", map[string]any{"group": "eng-memory", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "bob/eng-memory"})
	s.ok("bob", "share_project", map[string]any{"project": "acme/eng-memory", "group": "eng-memory", "permission": "r"})
	hasAll(t, s.ok("carol", "list_shared_projects", nil), "acme/eng-memory (group=bob/eng-memory, perms=r)")
	hasAll(t, s.ok("carol", "get_facts", map[string]any{"fact_ids": []string{id}, "project": "acme/eng-memory"}), "Returned 1 facts")
	s.refused("carol", "add_membership", map[string]any{
		"fact_id": string(types.NewFactID()), "project": "acme/eng-memory",
		"fact": map[string]any{"content": "x", "caller_user": "carol", "owner_user": "carol"},
	}, "is read-only")

	// Grants: the creator and admins manage them, nobody else; only the
	// organization's own groups qualify.
	s.refused("carol", "share_project", map[string]any{"project": "acme/eng-memory", "group": "bob/eng-memory", "permission": "rw"}, "not an organization project you created or administer")
	s.refused("bob", "share_project", map[string]any{"project": "acme/leads", "group": "eng-memory", "permission": "rw"}, "not an organization project you created or administer")
	s.refused("dave", "share_project", map[string]any{"project": "acme/eng-memory", "group": "x", "permission": "rw"}, "not an organization project you created or administer")
	s.ok("alice", "create_group", map[string]any{"name": "everyone-eng", "org": true})
	s.refused("bob", "create_group", map[string]any{"name": "nope", "org": true}, "only an admin")
	s.ok("alice", "invite_to_group", map[string]any{"group": "acme/everyone-eng", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "acme/everyone-eng"})
	s.ok("alice", "share_project", map[string]any{"project": "leads", "org": true, "group": "acme/everyone-eng", "permission": "rw"})
	hasAll(t, s.ok("carol", "list_shared_projects", nil), "acme/leads (group=acme/everyone-eng, perms=rw)")
	hasAll(t, s.ok("alice", "list_groups", nil), "Organization groups you manage", "acme/everyone-eng")
	s.ok("alice", "unshare_project", map[string]any{"project": "acme/leads", "group": "acme/everyone-eng"})
	hasNone(t, s.ok("carol", "list_shared_projects", nil), "acme/leads")

	// With the setting off, only admins create projects.
	off := false
	s.refused("bob", "set_org_settings", map[string]any{"member_create_projects": off}, "only an organization admin")
	s.ok("alice", "set_org_settings", map[string]any{"member_create_projects": off})
	s.refused("bob", "create_org_project", map[string]any{"name": "another"}, "only admins create organization projects")
	s.ok("alice", "create_org_project", map[string]any{"name": "another"})
}

// Facts outlive their sharer: a member takes back what they shared, an
// admin takes back anything, and what a removed member shared stays.
func TestOrgProjectFactsOutliveMembers(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol")
	s.acme()
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol"})
	s.ok("carol", "accept_org_invitation", map[string]any{"org": "acme"})
	s.ok("bob", "create_org_project", map[string]any{"name": "eng"})
	s.ok("bob", "invite_to_group", map[string]any{"group": "eng", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "bob/eng"})

	bobs := s.share("bob", "acme/eng", "bob learned the cache key format")
	carols := s.share("carol", "acme/eng", "carol found the flaky test")

	// carol is a writer, but bob's fact is not hers to remove.
	s.refused("carol", "remove_membership", map[string]any{"fact_id": bobs, "project": "acme/eng"}, "only they or an admin")
	s.refused("carol", "delete_memory", map[string]any{"fact_ids": []string{bobs}, "project": "acme/eng"}, "only they or an admin")
	s.ok("carol", "remove_membership", map[string]any{"fact_id": carols, "project": "acme/eng"})
	carols = s.share("carol", "acme/eng", "carol found the flaky test, again")

	// bob is removed: he loses the project, his fact stays, and carol
	// keeps reading it. She reaches the project through bob's group, so
	// an admin re-grants through a group that does not depend on him.
	s.ok("alice", "create_group", map[string]any{"name": "eng", "org": true})
	s.ok("alice", "invite_to_group", map[string]any{"group": "acme/eng", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "acme/eng"})
	s.ok("alice", "share_project", map[string]any{"project": "acme/eng", "group": "acme/eng", "permission": "rw"})
	s.ok("alice", "remove_org_member", map[string]any{"account": "bob"})
	s.refused("bob", "get_facts", map[string]any{"fact_ids": []string{bobs}, "project": "acme/eng"}, "no project")
	hasNone(t, s.ok("bob", "list_shared_projects", nil), "acme/eng")
	hasAll(t, s.ok("carol", "get_facts", map[string]any{"fact_ids": []string{bobs, carols}, "project": "acme/eng"}), "Returned 2 facts")
	s.refused("carol", "remove_membership", map[string]any{"fact_id": bobs, "project": "acme/eng"}, "only they or an admin")
	s.ok("alice", "remove_membership", map[string]any{"fact_id": bobs, "project": "acme/eng"})
	s.refused("carol", "get_facts", map[string]any{"fact_ids": []string{bobs}, "project": "acme/eng"}, "is not in project")
}

// A shared project moves into the organization with its facts and
// grants, and the old name keeps taking shares.
func TestOrgTransferProject(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol")
	s.acme()
	s.ok("alice", "invite_to_org", map[string]any{"email": "carol"})
	s.ok("carol", "accept_org_invitation", map[string]any{"org": "acme"})

	s.ok("bob", "create_project", map[string]any{"name": "team"})
	s.ok("bob", "create_group", map[string]any{"name": "crew"})
	s.ok("bob", "invite_to_group", map[string]any{"group": "crew", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "bob/crew"})
	s.ok("bob", "share_project", map[string]any{"project": "team", "group": "crew", "permission": "rw"})
	fromBob := s.share("bob", "team", "bob's note")
	fromCarol := s.share("carol", "bob/team", "carol's note")

	s.refused("carol", "transfer_project", map[string]any{"project": "bob/team"}, "one of your own projects")
	s.refused("carol", "transfer_project", map[string]any{"project": "nothing"}, "not found")
	out := s.ok("bob", "transfer_project", map[string]any{"project": "team"})
	hasAll(t, out, "Moved team to acme/team: 2 facts", "bob/crew (rw)")
	s.refused("bob", "transfer_project", map[string]any{"project": "team"}, "already moved")

	// Readers see the organization's copy, with both facts and who
	// shared each, and no longer the old one.
	listing := s.ok("carol", "list_shared_projects", nil)
	hasAll(t, listing, "acme/team (group=bob/crew, perms=rw)")
	hasNone(t, listing, "bob/team")
	hasAll(t, s.ok("carol", "get_facts", map[string]any{"fact_ids": []string{fromBob, fromCarol}, "project": "acme/team"}), "Returned 2 facts")
	rows := s.ok("alice", "list_memberships_since", map[string]any{"since": "2000-01-01T00:00:00Z", "project": "acme/team"})
	hasAll(t, rows, "Returned 2 memberships")

	// Shares aimed at the old name, by a grantee or by the old owner,
	// land in the organization's project.
	viaOld := s.share("carol", "bob/team", "carol, after the move")
	viaOwn := s.share("bob", "team", "bob, after the move")
	hasAll(t, s.ok("alice", "get_facts", map[string]any{"fact_ids": []string{viaOld, viaOwn}, "project": "acme/team"}), "Returned 2 facts")
	// A client shares into its own project by id alone, the fact being
	// in its root already. That too lands in the organization's project.
	added := s.ok("bob", "add_memory", map[string]any{"content": "bob's own fact, shared by id"})
	ownID := added[strings.Index(added, "id=")+3:][:36]
	s.ok("bob", "add_membership", map[string]any{"fact_id": ownID, "project": "team"})
	hasAll(t, s.ok("carol", "get_facts", map[string]any{"fact_ids": []string{ownID}, "project": "acme/team"}), "Returned 1 facts")

	// The project no longer depends on bob: with him gone, an admin
	// re-grants and carol carries on.
	s.ok("alice", "create_group", map[string]any{"name": "team", "org": true})
	s.ok("alice", "invite_to_group", map[string]any{"group": "acme/team", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "acme/team"})
	s.ok("alice", "share_project", map[string]any{"project": "acme/team", "group": "acme/team", "permission": "rw"})
	removed := s.ok("alice", "remove_org_member", map[string]any{"account": "bob"})
	hasNone(t, removed, "only admins can reach them")
	hasAll(t, s.ok("carol", "get_facts", map[string]any{"fact_ids": []string{fromBob}, "project": "acme/team"}), "Returned 1 facts")
	again := s.share("carol", "bob/team", "carol, after bob left")
	hasAll(t, s.ok("alice", "get_facts", map[string]any{"fact_ids": []string{again}, "project": "acme/team"}), "Returned 1 facts")
	s.refused("bob", "add_membership", map[string]any{
		"fact_id": string(types.NewFactID()), "project": "team",
		"fact": map[string]any{"content": "x", "caller_user": "bob", "owner_user": "bob"},
	}, "no project")
}

// Group invitations are announced too, once, and through share_updates
// for a local server's agent even when the account has sharing off.
func TestInviteNotices(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob")
	s.ok("alice", "create_group", map[string]any{"name": "g"})
	s.ok("alice", "invite_to_group", map[string]any{"group": "g", "user": "bob"})
	out := s.ok("bob", "share_updates", nil)
	hasAll(t, out, `"notices"`, "invited to the group alice/g", `"sharing": "off"`)
	// Told once: with nothing new and sharing off, the call errors as
	// it always did.
	s.refused("bob", "share_updates", nil, "sharing")
	hasNone(t, s.ok("bob", "whoami", nil), "NOTICE")
	// Answered, then invited again: it is news again.
	s.ok("bob", "leave_group", map[string]any{"group": "alice/g"})
	s.ok("alice", "invite_to_group", map[string]any{"group": "g", "user": "bob"})
	hasAll(t, s.ok("bob", "whoami", nil), "NOTICE", "alice/g")
}

// An identity provider's word decides membership of the organizations
// mapped to it, and of no others.
func TestSyncIDPOrg(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob", "carol")
	s.acme()
	st := orgStore()
	if err := st.SetIDPOrg("acme", "org_acme"); err != nil {
		t.Fatal(err)
	}
	in := func(user string) string {
		slug, _, err := st.OrgOf(user)
		if err != nil {
			t.Fatal(err)
		}
		return slug
	}
	oidc := func(user, org string) serverauth.Identity {
		return serverauth.Identity{User: user, IDPOrg: org, IDPOrgKnown: true}
	}

	// A token of a kind that carries no claim changes nothing.
	syncIDPOrg(serverauth.Identity{User: "bob"})
	if in("bob") != "acme" {
		t.Fatal("a key without claims moved bob")
	}
	// carol signs in to the mapped organization: she is placed in it.
	syncIDPOrg(oidc("carol", "org_acme"))
	if in("carol") != "acme" {
		t.Fatalf("carol is in %s, want acme", in("carol"))
	}
	// bob's sign-in no longer carries it: the provider removed him, so
	// he loses the organization and its groups.
	s.ok("carol", "create_group", map[string]any{"name": "c"})
	s.ok("carol", "invite_to_group", map[string]any{"group": "c", "user": "bob"})
	s.ok("bob", "accept_invitation", map[string]any{"group": "carol/c"})
	syncIDPOrg(oidc("bob", ""))
	if in("bob") != orgs.DefaultSlug {
		t.Fatalf("bob is in %s, want the default", in("bob"))
	}
	if isMember, _ := permissions.IsGroupMember(s.root, "bob", "carol/c"); isMember {
		t.Fatal("bob kept a group in the organization he was removed from")
	}
	// The last admin is never dropped this way, and keeps her groups.
	s.ok("alice", "create_group", map[string]any{"name": "a"})
	s.ok("alice", "invite_to_group", map[string]any{"group": "a", "user": "carol"})
	s.ok("carol", "accept_invitation", map[string]any{"group": "alice/a"})
	syncIDPOrg(oidc("alice", ""))
	if in("alice") != "acme" {
		t.Fatal("the last admin was removed by a claim")
	}
	if isMember, _ := permissions.IsGroupMember(s.root, "carol", "alice/a"); !isMember {
		t.Fatal("the last admin stayed but her group was emptied")
	}
	// An organization with no mapping ignores claims entirely.
	if err := st.SetIDPOrg("acme", ""); err != nil {
		t.Fatal(err)
	}
	syncIDPOrg(oidc("carol", ""))
	syncIDPOrg(oidc("carol", "org_unknown"))
	if in("carol") != "acme" {
		t.Fatal("a claim moved a member of an unmapped organization")
	}
	// Joining by claim from the default organization waits for clean
	// groups, like any move: bob still owns nothing shared, so he joins;
	// with a shared group in the default organization he would not.
	if err := st.SetIDPOrg("acme", "org_acme"); err != nil {
		t.Fatal(err)
	}
	s.ok("alice", "set_org_role", map[string]any{"account": "carol", "role": "member"})
	if err := permissions.CreateGroup(s.root, "bob", "mine"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.InviteToGroup(s.root, "bob", "mine", "dave"); err != nil {
		t.Fatal(err)
	}
	syncIDPOrg(oidc("bob", "org_acme"))
	if in("bob") != orgs.DefaultSlug {
		t.Fatal("bob joined by claim while still sharing a group in the default organization")
	}
	if err := permissions.RemoveFromGroup(s.root, "bob", "mine", "dave"); err != nil {
		t.Fatal(err)
	}
	syncIDPOrg(oidc("bob", "org_acme"))
	if in("bob") != "acme" {
		t.Fatalf("bob is in %s, want acme", in("bob"))
	}
}

// invites records what was sent to the identity provider.
type recordingDirectory struct{ invites []string }

func (d *recordingDirectory) Invite(_ context.Context, email, orgName, inviter string) error {
	d.invites = append(d.invites, email+"|"+orgName+"|"+inviter)
	if strings.HasPrefix(email, "fail") {
		return errors.New("provider said no")
	}
	return nil
}

// The identity provider is asked to invite only people who have no
// account yet, and its failure does not undo the invitation.
func TestOrgDirectoryInvites(t *testing.T) {
	s := newOrgServer(t, true, "alice", "bob")
	d := &recordingDirectory{}
	SetOrgDirectory(d)
	s.ok("alice", "create_org", map[string]any{"slug": "acme", "name": "Acme Inc"})
	hasNone(t, s.ok("alice", "invite_to_org", map[string]any{"email": "bob"}), "emailed")
	hasAll(t, s.ok("alice", "invite_to_org", map[string]any{"email": "new@example.com"}), "sign-in invitation was emailed")
	hasAll(t, s.ok("alice", "invite_to_org", map[string]any{"email": "fail@example.com"}), "could not be sent", "provider said no")
	if len(d.invites) != 2 || d.invites[0] != "new@example.com|Acme Inc|alice" {
		t.Fatalf("directory invites = %v", d.invites)
	}
	hasAll(t, s.ok("alice", "org_status", nil), "fail@example.com", "new@example.com")
}
