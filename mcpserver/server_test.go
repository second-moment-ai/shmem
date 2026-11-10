package mcpserver

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

func newTestLLM() llm.LLM {
	return llm.NewMockLLM()
}

// isolateProjectEnv points shmem at a throwaway DB and escapes the
// current working directory so project resolution can't walk up into a
// developer checkout's .shmem/project marker (absent on CI, present in a
// working tree — it resolves to "shmem"). Without this, a fact added
// under an empty scope is tagged with the ambient "shmem" project and
// leaks a phantom membership into these assertions.
func isolateProjectEnv(t *testing.T) {
	t.Helper()
	t.Setenv("SHMEM_DB_PATH", t.TempDir())
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Chdir(t.TempDir())
}

// addMemory is a test helper that calls AddMemory with env-var-based identity.
func addMemory(l llm.LLM, content, source string) (string, error) {
	return AddMemory(l, RequestScope{}, content, source, GetCallerIdentity())
}

func TestAddMemory(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	result, err := addMemory(l, "Hello world", "user")
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}

	if !strings.Contains(result, "Memory stored") {
		t.Errorf("unexpected result: %s", result)
	}
	if !strings.Contains(result, "facts=1") {
		t.Errorf("expected facts=1 in result: %s", result)
	}
}

func TestAddMemoryMultiple(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	for i := 0; i < 3; i++ {
		_, err := addMemory(l, "fact number "+string(rune('A'+i)), "user")
		if err != nil {
			t.Fatalf("AddMemory #%d: %v", i, err)
		}
	}

	result, err := addMemory(l, "fourth fact", "llm")
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	if !strings.Contains(result, "facts=4") {
		t.Errorf("expected facts=4 in result: %s", result)
	}
}

func TestAddMemoryWithCallerIdentity(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "alice@macbook")
	t.Setenv("SHMEM_CALLER_AGENT", "claude-code")

	l := newTestLLM()
	result, err := addMemory(l, "test with caller", "user")
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	if !strings.Contains(result, "Memory stored") {
		t.Errorf("unexpected result: %s", result)
	}
}

func TestAddMemoryInvalidSource(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	result, err := addMemory(l, "test with bad source", "invalid_source")
	if err != nil {
		t.Fatalf("AddMemory: %v", err)
	}
	// Should default to "user"
	if !strings.Contains(result, "Memory stored") {
		t.Errorf("unexpected result: %s", result)
	}
}

func TestRecallMemoryEmpty(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)

	l := newTestLLM()
	result, err := RecallMemory(l, RequestScope{}, "hello", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if result != "No relevant memories found." {
		t.Errorf("expected no memories, got: %s", result)
	}
}

func TestRecallMemoryWithFacts(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Add some facts
	_, _ = addMemory(l, "The cat sat on the mat", "user")
	_, _ = addMemory(l, "The dog played in the park", "user")
	_, _ = addMemory(l, "Today's weather is sunny", "llm")

	// Recall
	result, err := RecallMemory(l, RequestScope{}, "cat", 10, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if !strings.Contains(result, "Found") {
		t.Errorf("expected Found in result: %s", result)
	}
	if !strings.Contains(result, "cat") {
		t.Errorf("expected cat in result: %s", result)
	}
}

func TestRecallMemoryWithCallerFilter(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)

	l := newTestLLM()

	// Add facts with caller identity
	t.Setenv("SHMEM_CALLER_USER", "alice")
	t.Setenv("SHMEM_CALLER_AGENT", "")
	_, _ = addMemory(l, "Alice's favorite food is pizza", "user")

	t.Setenv("SHMEM_CALLER_USER", "bob")
	_, _ = addMemory(l, "Bob's favorite food is sushi", "user")

	// Recall filtering by caller_user
	result, err := RecallMemory(l, RequestScope{}, "favorite food", 10, 0, 0, "", "", "alice", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if strings.Contains(result, "Bob") {
		t.Errorf("should not include Bob's facts: %s", result)
	}
}

func TestRecallMemoryTruncation(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Add a very long fact (simulating a tool call result)
	longContent := strings.Repeat("The quick brown fox jumps over the lazy dog. ", 200) // ~9000 chars
	_, _ = addMemory(l, longContent, "tool")

	// Recall with small per-fact limit
	result, err := RecallMemory(l, RequestScope{}, "fox", 10, 0, 50, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if !strings.Contains(result, "...[truncated]") {
		t.Errorf("expected truncation marker in result: %s", result[:200])
	}
	// 50 tokens * 3.5 chars = 175 chars max + marker
	if len(result) > 500 {
		t.Errorf("result too long after truncation: %d chars", len(result))
	}

	// Recall with large per-fact limit — should not truncate
	result2, err := RecallMemory(l, RequestScope{}, "fox", 10, 0, 5000, "", "", "", "")
	if err != nil {
		t.Fatalf("RecallMemory: %v", err)
	}
	if strings.Contains(result2, "...[truncated]") {
		t.Errorf("should not truncate with large max_fact_tokens")
	}
}

func TestGetStats(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()
	_, _ = addMemory(l, "test fact", "user")

	result, err := GetStats(l, RequestScope{})
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}

	if !strings.Contains(result, "Path:") {
		t.Errorf("expected Path in stats: %s", result)
	}
	if !strings.Contains(result, "Facts:") {
		t.Errorf("expected Facts in stats: %s", result)
	}
	if !strings.Contains(result, "Indexes:") {
		t.Errorf("expected Indexes in stats: %s", result)
	}
}

func TestListSources(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Empty
	result, err := ListSources(l, RequestScope{})
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	if result != "No memories stored." {
		t.Errorf("expected no memories, got: %s", result)
	}

	// With facts
	_, _ = addMemory(l, "user fact 1", "user")
	_, _ = addMemory(l, "user fact 2", "user")
	_, _ = addMemory(l, "llm fact 1", "llm")

	result, err = ListSources(l, RequestScope{})
	if err != nil {
		t.Fatalf("ListSources: %v", err)
	}
	if !strings.Contains(result, "total=3") {
		t.Errorf("expected total=3: %s", result)
	}
	if !strings.Contains(result, "user: 2") {
		t.Errorf("expected user: 2: %s", result)
	}
	if !strings.Contains(result, "llm: 1") {
		t.Errorf("expected llm: 1: %s", result)
	}
}

func TestAskMemory(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	l := newTestLLM()
	result, err := AskMemory(l, RequestScope{}, "What is the meaning of life?", "", "", "")
	if err != nil {
		t.Fatalf("AskMemory: %v", err)
	}
	if !strings.Contains(result, "No relevant memories found") {
		t.Errorf("expected 'No relevant memories found', got: %s", result)
	}
}

func TestListAllProjects(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_TREE_PATH", "")

	// No projects
	result, err := ListAllProjects(RequestScope{})
	if err != nil {
		t.Fatalf("ListAllProjects: %v", err)
	}
	if result != "No projects found." {
		t.Errorf("expected no projects, got: %s", result)
	}
}

func TestCurrentProject(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_ROOT", tmp)
	t.Setenv("SHMEM_PROJECT", "")
	t.Setenv("SHMEM_DEFAULT_PROJECT", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	// Escape any cwd-walked .shmem/project marker (the repo's own one
	// resolves to "shmem"). Project resolution in the unified-memory
	// model walks up cwd first; without this, the test sees the repo's
	// marker.
	t.Chdir(tmp)

	result, err := CurrentProjectScoped(RequestScope{})
	if err != nil {
		t.Fatalf("CurrentProject: %v", err)
	}
	if !strings.Contains(result, "Current project: default") {
		t.Errorf("expected default project: %s", result)
	}
}

func TestMatchesCaller(t *testing.T) {
	fact := types.Fact{
		CallerUser:  "alice",
		CallerAgent: "claude-code",
	}

	if !MatchesCaller(fact, "", "") {
		t.Error("no filters should match everything")
	}
	if !MatchesCaller(fact, "alice", "") {
		t.Error("matching user should pass")
	}
	if !MatchesCaller(fact, "", "claude-code") {
		t.Error("matching agent should pass")
	}
	if !MatchesCaller(fact, "alice", "claude-code") {
		t.Error("matching both should pass")
	}
	if MatchesCaller(fact, "bob", "") {
		t.Error("non-matching user should fail")
	}
	if MatchesCaller(fact, "", "other-agent") {
		t.Error("non-matching agent should fail")
	}
}

func TestMatchesCallerNilMetadata(t *testing.T) {
	fact := types.Fact{
		Metadata: nil,
	}

	if !MatchesCaller(fact, "", "") {
		t.Error("no filters + nil metadata should match")
	}
	if MatchesCaller(fact, "alice", "") {
		t.Error("user filter + nil metadata should not match")
	}
}

func TestGetCallerIdentity(t *testing.T) {
	t.Setenv("SHMEM_CALLER_USER", "test-user")
	t.Setenv("SHMEM_CALLER_AGENT", "test-agent")

	identity := GetCallerIdentity()
	if identity.User != "test-user" {
		t.Errorf("user = %q, want %q", identity.User, "test-user")
	}
	if identity.Agent != "test-agent" {
		t.Errorf("agent = %q, want %q", identity.Agent, "test-agent")
	}
}

func TestGetCallerIdentityEmpty(t *testing.T) {
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	identity := GetCallerIdentity()
	if identity.User != "" {
		t.Errorf("user = %q, want empty", identity.User)
	}
	if identity.Agent != "" {
		t.Errorf("agent = %q, want empty", identity.Agent)
	}
}

// recall_memory's implicit project scope includes the shared spaces the
// store mirrors: a replica holds only the space's "owner/name"
// membership, so filtering on the project alone hides it (shmem#75).
// An explicit project stays exact.
func TestRecallMemoryAutoScopeIncludesTeammateFacts(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_DEFAULT_PROJECT", "myapp")
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	// signed in as alice, as a previous pull would have recorded
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if err := os.WriteFile(filepath.Join(root, "remotes.json"),
		[]byte(`{"version":1,"default":"origin","remotes":{"origin":{"url":"https://shmem.example.com/mcp","token":"tok"}}}`), 0600); err != nil {
		t.Fatal(err)
	}
	state, err := sync.LoadState(filepath.Join(root, ".sync"), "https://shmem.example.com/mcp")
	if err != nil {
		t.Fatal(err)
	}
	state.Account = "alice@example.com"
	if err := state.Save(); err != nil {
		t.Fatal(err)
	}
	if _, err := projects.CreateProject("secret", ""); err != nil {
		t.Fatal(err)
	}
	if err := projects.SetProjectPrivate("secret", true); err != nil {
		t.Fatal(err)
	}
	l := newTestLLM()

	memDB, path, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	add := func(content, project, owner string) {
		f := types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: time.Now(), Project: project, CallerUser: owner, OwnerUser: owner}
		if owner == "bob@example.com" {
			f.Project, f.Metadata = "", map[string]string{store.ViaKey: store.ViaPull}
		}
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
		if f.Project == "" {
			if _, err := memDB.Store.AddMembership(f.ID, project, owner, time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	add("zebra migration plan, local", "myapp", "alice@laptop")
	add("zebra migration plan, from bob", "team-notes", "bob@example.com")
	add("zebra migration plan, private", "secret", "bob@example.com")
	add("zebra migration plan, other project", "otherapp", "alice@laptop")
	markCacheDirty(path)

	got, err := RecallMemory(l, RequestScope{}, "zebra migration plan", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "local") || !strings.Contains(got, "from bob") ||
		strings.Contains(got, "other project") || strings.Contains(got, "private") {
		t.Errorf("auto scope should return the project's fact and bob's in team-notes, not other or private projects':\n%s", got)
	}

	got, err = RecallMemory(l, RequestScope{Project: "myapp"}, "zebra migration plan", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "from bob") {
		t.Errorf("an explicit project should not pull in teammates' facts:\n%s", got)
	}
}

func TestRecallMemoryAutoScopeIncludesJoinedSpaces(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_DEFAULT_PROJECT", "myapp")
	l := newTestLLM()

	memDB, path, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	add := func(content, project string) types.Fact {
		f := types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: time.Now(), Project: project}
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
		return f
	}
	add("zebra migration plan, local", "myapp")
	add("zebra migration plan, other project", "otherapp")
	replica := add("zebra migration plan, from alice", "")
	if _, err := memDB.Store.AddMembership(replica.ID, "alice@example.com/team-notes", "alice@example.com", time.Time{}); err != nil {
		t.Fatal(err)
	}
	markCacheDirty(path)

	got, err := RecallMemory(l, RequestScope{}, "zebra migration plan", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "local") || !strings.Contains(got, "from alice") || strings.Contains(got, "other project") {
		t.Errorf("auto scope should return the project's fact and the space's, not other projects':\n%s", got)
	}

	got, err = RecallMemory(l, RequestScope{Project: "myapp"}, "zebra migration plan", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "from alice") {
		t.Errorf("an explicit project should not pull in shared spaces:\n%s", got)
	}
}
