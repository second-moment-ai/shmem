package mcpserver

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

func localCall(t *testing.T, cs *mcp.ClientSession, tool string, args map[string]any) (string, bool) {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	var b strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			b.WriteString(tc.Text)
		}
	}
	return b.String(), res.IsError
}

func TestLocalSharingToolsNeedAServer(t *testing.T) {
	isolateProjectEnv(t)
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) { return remotes.Remote{}, false }
	t.Cleanup(func() { forwardRemote = orig })
	cs := localSession(t)
	for tool, args := range map[string]map[string]any{
		"share_status": nil, "scan_shares": nil, "get_share_rules": nil, "set_sharing": {"enabled": true},
	} {
		out, isErr := localCall(t, cs, tool, args)
		if !isErr || !strings.Contains(out, "sharing needs a shmem server") {
			t.Errorf("%s with no remote = %q (error=%v); want the needs-a-server error", tool, out, isErr)
		}
	}
}

func TestLocalSharingToolsRelayToTheRemote(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}})
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: srv.URL + "/mcp", Token: "alice-token"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	cs := localSession(t)

	// Only the STDIO server relays: a caller with no identity on an
	// unauthenticated HTTP server is not the user whose credential it is.
	if out, isErr := localCall(t, cs, "share_status", nil); !isErr || !strings.Contains(out, "sharing needs a shmem server") {
		t.Fatalf("share_status without local sync = %q; want no relay", out)
	}
	defer EnableLocalSync()()

	if out, isErr := localCall(t, cs, "scan_shares", nil); !isErr || !strings.Contains(out, "set_sharing") {
		t.Fatalf("scan_shares before opting in = %q; want the account's opt-in error from the server", out)
	}
	if _, isErr := localCall(t, cs, "set_sharing", map[string]any{"enabled": true}); isErr {
		t.Fatal("set_sharing should reach the server")
	}
	if !staging.AccountSharingEnabled(aliceRoot) {
		t.Fatal("the relayed set_sharing should turn sharing on for alice on the server")
	}
	out, isErr := localCall(t, cs, "set_share_rules", map[string]any{"content": "rules:\n  - title: t\n    criteria: c\n"})
	if isErr {
		t.Fatalf("set_share_rules: %s", out)
	}
	if cfg, err := staging.LoadRulesConfig(aliceRoot); err != nil || len(cfg.Rules) != 1 {
		t.Fatalf("rules should land in alice's root on the server: %+v %v", cfg, err)
	}
}

// The group tools need a server too, and a local caller's calls go to
// the remote like the other sharing tools.
func TestLocalGroupToolsRelayToTheRemote(t *testing.T) {
	isolateProjectEnv(t)
	users := t.TempDir()
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{
		"alice-token": {User: "alice", Root: filepath.Join(users, "alice")},
		"bob-token":   {User: "bob", Root: filepath.Join(users, "bob")},
	})
	bob, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: "bob-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { bob.Close() })
	call(t, bob, "create_project", map[string]any{"name": "notes"})
	call(t, bob, "create_group", map[string]any{"name": "crew"})
	call(t, bob, "invite_to_group", map[string]any{"group": "bob/crew", "user": "alice"})

	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: srv.URL + "/mcp", Token: "alice-token"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)

	if out, isErr := localCall(t, cs, "accept_invitation", map[string]any{"group": "bob/crew"}); isErr {
		t.Fatalf("accept_invitation: %s", out)
	}
	call(t, bob, "share_project", map[string]any{"project": "notes", "group": "bob/crew", "permission": "r"})
	if out, isErr := localCall(t, cs, "list_shared_projects", nil); isErr || !strings.Contains(out, "bob/notes") {
		t.Errorf("list_shared_projects = %q (error=%v); want bob/notes from the remote", out, isErr)
	}
	if out, isErr := localCall(t, cs, "list_groups", nil); isErr || !strings.Contains(out, "bob/crew") {
		t.Errorf("list_groups = %q (error=%v); want bob/crew from the remote", out, isErr)
	}

	// A grant made through the relay is mirrored locally, where status
	// and scoping read it, and a relayed unshare clears it again.
	alice, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: "alice-token"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { alice.Close() })
	call(t, alice, "create_project", map[string]any{"name": "plans"})
	if out, isErr := localCall(t, cs, "share_project", map[string]any{"project": "plans", "group": "bob/crew", "permission": "rw"}); isErr {
		t.Fatalf("share_project: %s", out)
	}
	if g := localGrants(t, "plans"); len(g) != 1 || g[0].Group != "bob/crew" || g[0].Perms != "rw" {
		t.Errorf("local grants after a relayed share = %+v; want bob/crew rw", g)
	}
	if out, isErr := localCall(t, cs, "unshare_project", map[string]any{"project": "plans", "group": "bob/crew"}); isErr {
		t.Fatalf("unshare_project: %s", out)
	}
	if g := localGrants(t, "plans"); len(g) != 0 {
		t.Errorf("local grants after a relayed unshare = %+v; want none", g)
	}

	// A relayed group delete takes the group's mirrored grants with it,
	// as the server takes the grants themselves.
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"create_group", map[string]any{"name": "mine"}},
		{"share_project", map[string]any{"project": "plans", "group": "alice/mine", "permission": "r"}},
	} {
		if out, isErr := localCall(t, cs, c.tool, c.args); isErr {
			t.Fatalf("%s: %s", c.tool, out)
		}
	}
	if g := localGrants(t, "plans"); len(g) != 1 {
		t.Fatalf("local grants after sharing with alice/mine = %+v; want the one", g)
	}
	if out, isErr := localCall(t, cs, "delete_group", map[string]any{"group": "alice/mine"}); isErr {
		t.Fatalf("delete_group: %s", out)
	}
	if g := localGrants(t, "plans"); len(g) != 0 {
		t.Errorf("local grants after a relayed group delete = %+v; want none", g)
	}
}

// An agent on a local store creates a project, writes to it, and shares
// it: create_project goes to the remote, where share_project looks for
// the project, and is mirrored locally.
func TestLocalCreateProjectRelaysToTheRemote(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("HOME", t.TempDir()) // the local projects dir
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}})
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: srv.URL + "/mcp", Token: "alice-token"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)

	if out, isErr := localCall(t, cs, "create_project", map[string]any{"name": "plans", "description": "roadmap"}); isErr {
		t.Fatalf("create_project: %s", out)
	}
	if _, err := os.Stat(filepath.Join(aliceRoot, "projects", "plans")); err != nil {
		t.Errorf("the relayed create_project should create plans in alice's root on the server: %v", err)
	}
	if out, _ := localCall(t, cs, "list_projects", nil); !strings.Contains(out, "plans") {
		t.Errorf("list_projects = %q; want the locally mirrored plans", out)
	}
	if out, isErr := localCall(t, cs, "create_project", map[string]any{"name": "plans"}); !isErr || !strings.Contains(out, "already exists") {
		t.Errorf("second create_project = %q (error=%v); want the server's already-exists error", out, isErr)
	}

	if out, isErr := localCall(t, cs, "add_memory", map[string]any{"content": "ship the roadmap in Q3", "project": "plans"}); isErr {
		t.Fatalf("add_memory: %s", out)
	}
	if out, isErr := localCall(t, cs, "create_group", map[string]any{"name": "crew"}); isErr {
		t.Fatalf("create_group: %s", out)
	}
	if out, isErr := localCall(t, cs, "share_project", map[string]any{"project": "plans", "group": "alice/crew", "permission": "r"}); isErr {
		t.Fatalf("share_project after a relayed create_project: %s", out)
	}
	if g := localGrants(t, "plans"); len(g) != 1 || g[0].Group != "alice/crew" {
		t.Errorf("local grants = %+v; want alice/crew", g)
	}
}

// A project made before the store had a remote exists only here; once a
// remote is added, sharing it creates it there first rather than failing
// with the server's "not found".
func TestLocalProjectFromBeforeTheRemoteCanBeShared(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("HOME", t.TempDir()) // the local projects dir
	aliceRoot := filepath.Join(t.TempDir(), "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{"alice-token": {User: "alice", Root: aliceRoot}})
	remote, hasRemote := remotes.Remote{}, false
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) { return remote, hasRemote }
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)

	if out, isErr := localCall(t, cs, "create_project", map[string]any{"name": "plans", "description": "roadmap"}); isErr {
		t.Fatalf("create_project with no remote: %s", out)
	}
	if _, err := os.Stat(filepath.Join(aliceRoot, "projects", "plans")); err == nil {
		t.Fatal("with no remote, plans should exist only locally")
	}

	remote, hasRemote = remotes.Remote{URL: srv.URL + "/mcp", Token: "alice-token"}, true
	if out, isErr := localCall(t, cs, "create_group", map[string]any{"name": "crew"}); isErr {
		t.Fatalf("create_group: %s", out)
	}
	if out, isErr := localCall(t, cs, "share_project", map[string]any{"project": "plans", "group": "alice/crew", "permission": "r"}); isErr {
		t.Fatalf("share_project of a project made before the remote: %s", out)
	}
	if _, err := os.Stat(filepath.Join(aliceRoot, "projects", "plans")); err != nil {
		t.Errorf("sharing should have created plans on the server: %v", err)
	}
	if g := localGrants(t, "plans"); len(g) != 1 || g[0].Group != "alice/crew" {
		t.Errorf("local grants = %+v; want alice/crew", g)
	}
	// A project that exists nowhere still gets the server's own error.
	if out, isErr := localCall(t, cs, "share_project", map[string]any{"project": "ghost", "group": "alice/crew", "permission": "r"}); !isErr || !strings.Contains(out, "not found") {
		t.Errorf("share_project of an unknown project = %q (error=%v); want not found", out, isErr)
	}
}

// With no remote, a local create_project makes the project locally, as
// the CLI does.
func TestLocalCreateProjectWithNoRemote(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("HOME", t.TempDir()) // the local projects dir
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) { return remotes.Remote{}, false }
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)

	if out, isErr := localCall(t, cs, "create_project", map[string]any{"name": "plans"}); isErr {
		t.Fatalf("create_project: %s", out)
	}
	path, err := projects.GetProjectPath("plans")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Errorf("create_project should make the local project dir: %v", err)
	}
	if out, isErr := localCall(t, cs, "create_project", map[string]any{"name": "../x"}); !isErr {
		t.Errorf("create_project with an invalid name = %q; want an error", out)
	}
}

func localGrants(t *testing.T, project string) []permissions.Grant {
	t.Helper()
	path, err := projects.GetProjectPath(project)
	if err != nil {
		t.Fatalf("no local project %s: %v", project, err)
	}
	pp, err := permissions.LoadProjectPermissions(path)
	if err != nil || pp == nil {
		return nil
	}
	return pp.Grants
}

func TestLocalGroupToolsNeedAServer(t *testing.T) {
	isolateProjectEnv(t)
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) { return remotes.Remote{}, false }
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)
	out, isErr := localCall(t, cs, "list_shared_projects", nil)
	if !isErr || !strings.Contains(out, "sharing needs a shmem server") {
		t.Errorf("list_shared_projects with no remote = %q (error=%v); want the needs-a-server error", out, isErr)
	}
}

// A relayed call that would write to a project local-only here is
// refused before it reaches the account: relaying it would put the
// project back there.
func TestLocalSharingRefusesLocalOnlyTarget(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	if err := projects.SetLocalOnly("old-job", true); err != nil {
		t.Fatal(err)
	}
	// A remote nothing listens on: a call that got past the check would
	// fail to connect instead.
	orig := forwardRemote
	forwardRemote = func() (remotes.Remote, bool) {
		return remotes.Remote{URL: "http://127.0.0.1:1/mcp"}, true
	}
	t.Cleanup(func() { forwardRemote = orig })
	defer EnableLocalSync()()
	cs := localSession(t)
	for tool, args := range map[string]map[string]any{
		"share_facts":   {"fact_ids": []string{"f1"}, "to": "old-job"},
		"unshare_facts": {"fact_id": "f1", "from": "old-job"},
		"share_project": {"project": "old-job", "group": "alice/team", "permission": "r"},
		// Aiming a nomination there would ship it there on a later
		// share with no to.
		"retarget_nomination": {"nomination_id": "n-1", "to": "old-job"},
	} {
		out, isErr := localCall(t, cs, tool, args)
		if !isErr || !strings.Contains(out, `"old-job" is local-only on this machine`) || !strings.Contains(out, "shmem admin project sync old-job") {
			t.Errorf("%s into a local-only project = %q (error=%v); want the local-only refusal", tool, out, isErr)
		}
	}
	// Another account's space of the same name isn't this machine's.
	if p := localOnlyTarget("share_facts", map[string]any{"to": "alice/old-job"}); p != "" {
		t.Errorf("localOnlyTarget(alice/old-job) = %q", p)
	}
	if p := localOnlyTarget("share_facts", map[string]any{"to": "work"}); p != "" {
		t.Errorf("localOnlyTarget(work) = %q", p)
	}
}
