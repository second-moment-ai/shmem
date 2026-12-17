package mcpserver

import (
	"encoding/json"
	"github.com/second-moment-ai/shmem/internal/projects"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// setupTestUsers creates a temp root with two user directories and a user registry.
func setupTestUsers(t *testing.T) (shmemRoot string, aliceRoot string, bobRoot string) {
	t.Helper()
	shmemRoot = t.TempDir()
	aliceRoot = filepath.Join(shmemRoot, "users", "alice")
	bobRoot = filepath.Join(shmemRoot, "users", "bob")
	if err := os.MkdirAll(aliceRoot, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(bobRoot, 0700); err != nil {
		t.Fatal(err)
	}

	SetServerRoot(shmemRoot)
	rebuildUserRegistry(map[string]string{"alice": aliceRoot, "bob": bobRoot})
	return
}

// mkTestProject creates a project directory for a user.
func mkTestProject(t *testing.T, userRoot, projectName string) string {
	t.Helper()
	p := filepath.Join(userRoot, "projects", projectName)
	if err := os.MkdirAll(filepath.Join(p, "facts"), 0700); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestCheckPermissionOwnProject(t *testing.T) {
	setupTestUsers(t)

	scope := RequestScope{Root: "/data/alice", User: "alice", Project: "my-app"}
	if err := checkPermission(&scope, permissions.PermRead); err != nil {
		t.Errorf("own project should always be allowed: %v", err)
	}
}

func TestCheckPermissionSTDIOMode(t *testing.T) {
	setupTestUsers(t)

	// Empty user = STDIO mode, always allowed.
	scope := RequestScope{Project: "alice/anything"}
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		t.Errorf("STDIO mode should skip checks: %v", err)
	}
}

func TestCheckPermissionCrossUserDenied(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)

	// Alice creates a project but doesn't share it.
	mkTestProject(t, aliceRoot, "secret")

	// Bob tries to access alice/secret.
	scope := RequestScope{Root: "/data/bob", User: "bob", Project: "alice/secret"}
	err := checkPermission(&scope, permissions.PermRead)
	if err == nil {
		t.Fatal("unshared cross-user access should be denied")
	}

	// Now alice shares with a group.
	_ = permissions.CreateGroup(shmemRoot, "alice", "team")
	_ = permissions.InviteToGroup(shmemRoot, "alice", "alice/team", "bob")
	_ = permissions.AcceptInvitation(shmemRoot, "bob", "alice/team")

	projectPath := filepath.Join(aliceRoot, "projects", "secret")
	_ = permissions.SaveProjectPermissions(projectPath, &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/team", Perms: permissions.PermRead}},
	})

	// Bob can now read.
	scope = RequestScope{Root: "/data/bob", User: "bob", Project: "alice/secret"}
	if err := checkPermission(&scope, permissions.PermRead); err != nil {
		t.Errorf("shared read should be allowed: %v", err)
	}
	// Scope should be rewritten.
	if scope.Root != aliceRoot {
		t.Errorf("scope.Root should be rewritten to alice's root, got %q", scope.Root)
	}
	if scope.Project != "secret" {
		t.Errorf("scope.Project should be rewritten to 'secret', got %q", scope.Project)
	}

	// Bob cannot write.
	scope = RequestScope{Root: "/data/bob", User: "bob", Project: "alice/secret"}
	if err := checkPermission(&scope, permissions.PermWrite); err == nil {
		t.Error("read-only group member should not have write access")
	}
}

func TestCheckPermissionCrossUserRW(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)

	mkTestProject(t, aliceRoot, "shared-app")

	_ = permissions.CreateGroup(shmemRoot, "alice", "writers")
	_ = permissions.InviteToGroup(shmemRoot, "alice", "alice/writers", "bob")
	_ = permissions.AcceptInvitation(shmemRoot, "bob", "alice/writers")

	projectPath := filepath.Join(aliceRoot, "projects", "shared-app")
	_ = permissions.SaveProjectPermissions(projectPath, &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/writers", Perms: permissions.PermRW}},
	})

	scope := RequestScope{Root: "/data/bob", User: "bob", Project: "alice/shared-app"}
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		t.Errorf("rw group member should have write access: %v", err)
	}
	if !scope.CrossUser {
		t.Error("cross-user resolution should set scope.CrossUser")
	}
	if scope.Owner != "alice" {
		t.Errorf("scope.Owner should be the root's owner, got %q", scope.Owner)
	}
}

func TestCheckPermissionCoWritableSpace(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)

	mkTestProject(t, aliceRoot, "team-wiki")

	_ = permissions.CreateGroup(shmemRoot, "alice", "publishers")
	_ = permissions.InviteToGroup(shmemRoot, "alice", "alice/publishers", "bob")
	_ = permissions.AcceptInvitation(shmemRoot, "bob", "alice/publishers")

	projectPath := filepath.Join(aliceRoot, "projects", "team-wiki")
	_ = permissions.SaveProjectPermissions(projectPath, &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/publishers", Perms: "rw"}},
	})

	// Members of the granted group can write into the space; the scope
	// is fenced to it.
	scope := RequestScope{Root: "/data/bob", User: "bob", Project: "alice/team-wiki"}
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		t.Errorf("rw grant should allow writes: %v", err)
	}
	if !scope.CrossUser || scope.Project != "team-wiki" {
		t.Errorf("scope not rewritten for cross-user write: %+v", scope)
	}
}

func TestCheckPermissionUnknownUser(t *testing.T) {
	_, aliceRoot, _ := setupTestUsers(t)
	mkTestProject(t, aliceRoot, "app")

	// Carol doesn't exist in registry.
	scope := RequestScope{Root: "/data/carol", User: "carol", Project: "alice/app"}
	err := checkPermission(&scope, permissions.PermRead)
	// This should work because carol is not alice (cross-user check applies).
	// But alice/app will go through normal flow and carol won't be in any group.
	if err == nil {
		t.Error("unknown user accessing unshared project should be denied")
	}
}

func TestCheckPermissionDefaultProject(t *testing.T) {
	setupTestUsers(t)

	// Empty project = default, should always be allowed for own user.
	scope := RequestScope{Root: "/data/alice", User: "alice"}
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		t.Errorf("default project should be allowed: %v", err)
	}
}

// Cross-user resolution must track the auth directory: a keys.json
// rotation that adds or drops a user has to reach userRegistry, or
// sharing would resolve against a stale user set.
func TestUseDirectoryTracksKeysFileReloads(t *testing.T) {
	keysPath := filepath.Join(t.TempDir(), "keys.json")
	write := func(kf keysfile.File) {
		t.Helper()
		data, err := json.Marshal(kf)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keysPath+".tmp", data, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(keysPath+".tmp", keysPath); err != nil {
			t.Fatal(err)
		}
	}
	write(keysfile.File{Keys: map[string]keysfile.Entry{
		"sk-alice-1": {User: "alice", Agent: "claude-code", Root: "/data/alice"},
		"sk-alice-2": {User: "alice", Agent: "gemini", Root: "/data/alice"},
	}})
	userRegistry.Store(nil)
	t.Cleanup(func() { userRegistry.Store(nil) })

	reg, err := keysfile.New(keysPath)
	if err != nil {
		t.Fatal(err)
	}
	reg.OnReload(useDirectory(reg))
	if got := userRegistry.Load().LookupRoot("alice"); got != "/data/alice" {
		t.Errorf("initial alice root = %q, want /data/alice", got)
	}

	write(keysfile.File{Keys: map[string]keysfile.Entry{
		"sk-bob": {User: "bob", Root: "/data/bob"},
	}})
	if err := reg.Reload(); err != nil {
		t.Fatal(err)
	}
	ur := userRegistry.Load()
	if got := ur.LookupRoot("bob"); got != "/data/bob" {
		t.Errorf("after reload, bob root = %q, want /data/bob", got)
	}
	if got := ur.LookupRoot("alice"); got != "" {
		t.Errorf("after reload, alice root = %q, want empty (removed)", got)
	}
}

// The server's read-only write refusal is what a client's delete
// matches to report a space as kept rather than fail (sharing.Delete);
// pin that the refusal the server actually emits is recognizable.
func TestCheckPermissionReadOnlyRefusalIsRecognizable(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)
	mkTestProject(t, aliceRoot, "team")
	_ = permissions.CreateGroup(shmemRoot, "alice", "readers")
	_ = permissions.InviteToGroup(shmemRoot, "alice", "alice/readers", "bob")
	_ = permissions.AcceptInvitation(shmemRoot, "bob", "alice/readers")
	_ = permissions.SaveProjectPermissions(filepath.Join(aliceRoot, "projects", "team"), &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/readers", Perms: permissions.PermRead}},
	})

	scope := RequestScope{Root: "/data/bob", User: "bob", Project: "alice/team"}
	err := checkPermission(&scope, permissions.PermWrite)
	if !permissions.IsReadOnlyRefusal(err) {
		t.Fatalf("write under a read grant: %v — not recognizable as a read-only refusal", err)
	}
}

// A project whose permissions can't be read is skipped but counted, so
// the listing can say it is incomplete instead of passing a partial
// listing off as complete (clients drop copies of spaces it omits).
func TestSharedProjectLinesCountsUnreadableProjects(t *testing.T) {
	shmemRoot, aliceRoot, _ := setupTestUsers(t)
	_ = permissions.CreateGroup(shmemRoot, "alice", "team")
	for _, name := range []string{"good", "broken"} {
		mkTestProject(t, aliceRoot, name)
	}
	_ = permissions.SaveProjectPermissions(filepath.Join(aliceRoot, "projects", "good"), &permissions.ProjectPermissions{
		Owner: "alice", Grants: []permissions.Grant{{Group: "alice/team", Perms: permissions.PermRead}},
	})
	if err := projects.WriteAccountStateAt(aliceRoot, "projects/broken/.permissions.json", []byte("{not json")); err != nil {
		t.Fatal(err)
	}

	lines, unreadable := sharedProjectLines(userRegistry.Load(), "bob", []string{"alice/team"})
	if len(lines) != 1 || !strings.Contains(lines[0], "alice/good") {
		t.Errorf("lines = %v, want just alice/good", lines)
	}
	if unreadable != 1 {
		t.Errorf("unreadable = %d, want 1 (the broken project)", unreadable)
	}
}
