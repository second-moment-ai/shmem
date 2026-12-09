package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// addScoped writes one fact into scope's store under the given project
// ("" for no project).
func addScoped(t *testing.T, l llm.LLM, scope RequestScope, project, content string) {
	t.Helper()
	s := scope
	s.Project = project
	if _, err := AddMemory(l, s, content, "user", GetCallerIdentity()); err != nil {
		t.Fatalf("AddMemory(%q): %v", project, err)
	}
}

// listScopedEnv isolates the process's project resolution and caller
// stamp, so facts land only where a test puts them.
func listScopedEnv(t *testing.T) {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")
}

// A scoped root holds its facts in one store and has no project dirs
// unless someone ran `project create`. The listing comes from the
// project tags on those facts.
func TestListAllProjectsScopedListsStoreTags(t *testing.T) {
	listScopedEnv(t)
	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	l := newTestLLM()
	addScoped(t, l, scope, "alpha", "the staging bucket lives in us-east-1")
	addScoped(t, l, scope, "alpha", "the nightly job runs at 02:00 UTC")
	addScoped(t, l, scope, "beta", "the cache is flushed on deploy")

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "alpha (2 facts)") {
		t.Errorf("expected alpha with 2 facts, got: %s", result)
	}
	if !strings.Contains(result, "beta (1 facts)") {
		t.Errorf("expected beta with 1 fact, got: %s", result)
	}
}

// An empty scoped store reports no projects, not an empty listing.
func TestListAllProjectsScopedEmptyStore(t *testing.T) {
	listScopedEnv(t)
	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if result != "No projects found." {
		t.Errorf("expected no projects, got: %s", result)
	}
}

// Facts in no project have no membership row, so the store counts them
// under "". They are the default project: listed and counted there,
// marked current when the request names no project, and never shown
// under a blank name.
func TestListAllProjectsScopedCountsDefaultProject(t *testing.T) {
	listScopedEnv(t)
	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	l := newTestLLM()
	addScoped(t, l, scope, "alpha", "the staging bucket lives in us-east-1")
	addScoped(t, l, scope, "", "a fact in the default project")

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected alpha, got: %s", result)
	}
	if !strings.Contains(result, "default (1 facts) *") {
		t.Errorf("expected default with 1 fact, marked current, got: %s", result)
	}
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, "   (") {
			t.Errorf("a project listed under a blank name: %q", result)
		}
	}
}

// A store holding nothing but facts in no project still has a project.
func TestListAllProjectsScopedOnlyDefaultProject(t *testing.T) {
	listScopedEnv(t)
	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	addScoped(t, newTestLLM(), scope, "", "the cache is flushed on deploy")

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "default (1 facts)") {
		t.Errorf("expected default with 1 fact, got: %s", result)
	}
}

// A project created but still empty has a config dir and no facts. It
// is listed, at 0.
func TestListAllProjectsScopedListsEmptyCreatedProject(t *testing.T) {
	listScopedEnv(t)
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "projects", "gamma"), 0o700); err != nil {
		t.Fatal(err)
	}
	scope := RequestScope{Root: root, User: "alice", Owner: "alice"}
	addScoped(t, newTestLLM(), scope, "alpha", "the staging bucket lives in us-east-1")

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "gamma (0 facts)") || !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected gamma at 0 beside alpha, got: %s", result)
	}
}

// An unreadable projects dir is an error, not a silently shortened
// listing.
func TestListAllProjectsScopedUnreadableProjectsDir(t *testing.T) {
	listScopedEnv(t)
	root := t.TempDir()
	// A regular file where the directory belongs: ReadDir fails with
	// something other than not-exist.
	if err := os.WriteFile(filepath.Join(root, "projects"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	scope := RequestScope{Root: root, User: "alice", Owner: "alice"}
	if _, err := ListAllProjects(scope); err == nil {
		t.Error("expected an error when the projects directory cannot be read")
	}
}

// The unscoped listing (stdio, local) reads the same store, where a
// project is a tag on facts and not a directory.
func TestListAllProjectsUnscopedListsStoreTags(t *testing.T) {
	listScopedEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	l := newTestLLM()
	addScoped(t, l, RequestScope{}, "alpha", "the staging bucket lives in us-east-1")
	addScoped(t, l, RequestScope{}, "beta", "the cache is flushed on deploy")
	addScoped(t, l, RequestScope{}, "beta", "the nightly job runs at 02:00 UTC")
	addScoped(t, l, RequestScope{}, "", "a fact in no project")

	result, err := ListAllProjects(RequestScope{})
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	for _, want := range []string{"alpha (1 facts)", "beta (2 facts)", "default (1 facts) *"} {
		if !strings.Contains(result, want) {
			t.Errorf("expected %q, got: %s", want, result)
		}
	}
}

// A fact shared in from another account's space carries an owner/name
// membership. That space is readable here but is not a project the
// caller can switch to, so list_projects leaves it out.
func TestListAllProjectsScopedSkipsForeignSpaces(t *testing.T) {
	const sharedID = "0193a5c4-7e2b-7c3d-9f10-2a4b6c8d0e1f"
	listScopedEnv(t)
	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	l := newTestLLM()
	addScoped(t, l, scope, "alpha", "the staging bucket lives in us-east-1")
	s := scope
	s.Project = "alpha"
	if _, err := AddMemoryFull(l, s, "the team rota is on the wiki", "user", GetCallerIdentity(), nil, sharedID, "", time.Time{}); err != nil {
		t.Fatalf("AddMemoryFull: %v", err)
	}
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		t.Fatalf("cachedDB: %v", err)
	}
	if _, err := memDB.Store.AddMembership(types.FactID(sharedID), "bob@example.com/team", "bob@example.com", time.Time{}); err != nil {
		t.Fatalf("AddMembership: %v", err)
	}
	release()

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if strings.Contains(result, "bob@example.com/team") {
		t.Errorf("foreign space listed as a project: %s", result)
	}
	if !strings.Contains(result, "alpha (2 facts)") {
		t.Errorf("expected alpha with 2 facts, got: %s", result)
	}
}

// A scoped listing reads only its own root: another account's projects,
// and the projects, registry, and local-only marks of the machine the
// server runs on, never appear in it.
func TestListAllProjectsScopedStaysInRoot(t *testing.T) {
	listScopedEnv(t)
	l := newTestLLM()
	alice := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	bob := RequestScope{Root: t.TempDir(), User: "bob", Owner: "bob"}
	addScoped(t, l, alice, "alpha", "the staging bucket lives in us-east-1")
	addScoped(t, l, bob, "bobsecret", "the payroll export runs on fridays")
	addScoped(t, l, RequestScope{}, "machinewide", "a fact in the server's own store")

	result, err := ListAllProjects(alice)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected alpha with 1 fact, got: %s", result)
	}
	for _, leak := range []string{"bobsecret", "machinewide", "local-only"} {
		if strings.Contains(result, leak) {
			t.Errorf("scoped listing shows %q from outside its root: %s", leak, result)
		}
	}
}

// Listing a new account's projects reads its store; it doesn't create
// one. A root with no db dir lists no projects and still has none after.
func TestListAllProjectsScopedDoesNotCreateStore(t *testing.T) {
	listScopedEnv(t)
	root := t.TempDir()
	scope := RequestScope{Root: root, User: "alice", Owner: "alice"}
	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if result != "No projects found." {
		t.Errorf("expected no projects, got: %s", result)
	}
	if _, err := os.Stat(filepath.Join(root, "db")); !os.IsNotExist(err) {
		t.Errorf("listing created %s (stat err %v)", filepath.Join(root, "db"), err)
	}
}

// A projects/default dir (default's ignore rules live there) doesn't
// make an empty default bucket a project: list_projects agrees with
// list_project_counts, which leaves it out.
func TestListAllProjectsScopedSkipsEmptyDefaultDir(t *testing.T) {
	listScopedEnv(t)
	root := t.TempDir()
	scope := RequestScope{Root: root, User: "alice", Owner: "alice"}
	addScoped(t, newTestLLM(), scope, "alpha", "the staging bucket lives in us-east-1")
	if err := os.MkdirAll(filepath.Join(root, "projects", "default"), 0o755); err != nil {
		t.Fatal(err)
	}
	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if strings.Contains(result, "default (") {
		t.Errorf("empty default bucket listed: %s", result)
	}
	if !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected alpha with 1 fact, got: %s", result)
	}
}
