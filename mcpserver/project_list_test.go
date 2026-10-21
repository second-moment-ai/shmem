package mcpserver

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// addScoped writes one fact into scope's unified DB under the given
// project tag.
func addScoped(t *testing.T, l llm.LLM, scope RequestScope, project, content string) {
	t.Helper()
	s := scope
	s.Project = project
	if _, err := AddMemory(l, s, content, "user", GetCallerIdentity()); err != nil {
		t.Fatalf("AddMemory(%s): %v", project, err)
	}
}

// A scoped root holds its facts in one unified DB and has no
// per-project directories unless someone ran `project create`. The
// listing must come from the project tags on those facts.
func TestListAllProjectsScopedListsUnifiedTags(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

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

// An empty scoped store still reports nothing, rather than an empty
// listing header.
func TestListAllProjectsScopedEmptyStore(t *testing.T) {
	isolateProjectEnv(t)

	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if result != "No projects found." {
		t.Errorf("expected no projects, got: %s", result)
	}
}

// Untagged facts are not a project. They must not show up as a
// nameless entry in the listing.
func TestListAllProjectsScopedSkipsUntagged(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	scope := RequestScope{Root: t.TempDir(), User: "alice", Owner: "alice"}
	l := newTestLLM()
	addScoped(t, l, scope, "alpha", "the staging bucket lives in us-east-1")
	if _, err := AddMemory(l, scope, "a fact with no project tag", "user", GetCallerIdentity()); err != nil {
		t.Fatalf("AddMemory(untagged): %v", err)
	}

	result, err := ListAllProjects(scope)
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected alpha, got: %s", result)
	}
	for _, line := range strings.Split(result, "\n") {
		if strings.HasPrefix(line, "   (") || strings.TrimSpace(line) == "(1 facts)" {
			t.Errorf("untagged facts listed as a nameless project: %q", result)
		}
	}
}

// The unscoped listing (stdio, local-only) reads the same unified DB,
// where a project is a tag and not a directory.
func TestListAllProjectsUnscopedListsUnifiedTags(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	addScoped(t, l, RequestScope{}, "alpha", "the staging bucket lives in us-east-1")
	addScoped(t, l, RequestScope{}, "beta", "the cache is flushed on deploy")
	addScoped(t, l, RequestScope{}, "beta", "the nightly job runs at 02:00 UTC")

	result, err := ListAllProjects(RequestScope{})
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if !strings.Contains(result, "alpha (1 facts)") {
		t.Errorf("expected alpha with 1 fact, got: %s", result)
	}
	if !strings.Contains(result, "beta (2 facts)") {
		t.Errorf("expected beta with 2 facts, got: %s", result)
	}
}
