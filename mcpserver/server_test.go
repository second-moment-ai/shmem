package mcpserver

import (
	"errors"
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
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
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	// Isolate from the real remotes.json: with no local LLM, AskMemory
	// would otherwise answer through the developer's own remote.
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_QA_PROVIDER", "ollama")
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
	closeCachesOnCleanup(t)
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

// With no local LLM and no remote, ask_memory returns the setup note as
// an error rather than raw facts or an Ollama connection failure.
func TestAskMemory_NoLLMReturnsSetupNote(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	t.Setenv("SHMEM_ROOT", t.TempDir())
	for _, k := range append(append([]string{}, llm.QAProviderChain...),
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY", "OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY") {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	t.Setenv("PATH", t.TempDir()) // no agent CLI to fall back on
	l := newTestLLM()
	_, _ = addMemory(l, "we chose per-seat proration", "user")

	_, err := AskMemory(l, RequestScope{}, "what proration do we use?", "", "", "")
	if !errors.Is(err, llm.ErrNoQAProvider) {
		t.Fatalf("AskMemory error = %v, want ErrNoQAProvider", err)
	}
	if !strings.Contains(err.Error(), "needs an LLM") {
		t.Errorf("error should carry the setup note; got %v", err)
	}
}

// An LLM set up after install is found at ask time and saved, so
// ask_memory answers without install being run again.
func TestAskMemory_AdoptsLLMSetUpSinceInstall(t *testing.T) {
	closeCachesOnCleanup(t)
	t.Setenv("SHMEM_TREE_PATH", t.TempDir())
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	for _, k := range append(append([]string{}, llm.QAProviderChain...),
		"ANTHROPIC_API_KEY", "SHMEM_ANTHROPIC_KEY", "OPENAI_API_KEY", "SHMEM_OPENAI_API_KEY",
		"GEMINI_API_KEY", "SHMEM_GEMINI_API_KEY", "OPENROUTER_API_KEY", "SHMEM_OPENROUTER_API_KEY",
		"CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "SHMEM_QA_MODEL", "CODEX_SANDBOX_NETWORK_DISABLED") {
		t.Setenv(k, "")
	}
	t.Setenv("SHMEM_OLLAMA_URL", "http://127.0.0.1:1")
	bin := t.TempDir()
	fake := "#!/bin/sh\nif [ \"$1\" = auth ]; then echo '{\"loggedIn\": true}'; exit 0; fi\ncat > /dev/null; echo 'per-seat proration'\n"
	if err := os.WriteFile(filepath.Join(bin, "claude"), []byte(fake), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	l := newTestLLM()
	_, _ = addMemory(l, "we chose per-seat proration", "user")

	if _, err := AskMemory(l, RequestScope{}, "what proration do we use?", "", "", ""); err != nil {
		t.Fatalf("AskMemory should answer through the signed-in Claude Code CLI: %v", err)
	}
	env, _ := os.ReadFile(filepath.Join(root, ".env"))
	if !strings.Contains(string(env), "SHMEM_QA_PROVIDER=claude-cli") {
		t.Errorf(".env should record the provider it found; got:\n%s", env)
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

	memDB, path, release, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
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

	memDB, path, release, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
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

// Memory with no project (what the Claude app connector saves) belongs
// to the account, so recall includes it under any project scope, auto
// or explicit, on a machine and on a server alike. A teammate reading
// one of your projects through a grant never sees it, and another
// person's replica never comes in that way.
func TestRecallMemoryIncludesAccountWideMemory(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_DEFAULT_PROJECT", "myapp")
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	l := newTestLLM()

	memDB, path, release, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	add := func(content, project, owner string, meta map[string]string) {
		f := types.Fact{ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: time.Now(), Project: project, CallerUser: owner, OwnerUser: owner, Metadata: meta}
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	add("zebra migration plan, in myapp", "myapp", "alice@laptop", nil)
	add("zebra migration plan, note to self", "", "alice@laptop", nil)
	add("zebra migration plan, in otherapp", "otherapp", "alice@laptop", nil)
	add("zebra migration plan, bob's replica", "", "bob@example.com", map[string]string{store.ViaKey: store.ViaPull})
	markCacheDirty(path)

	for _, scope := range []RequestScope{{}, {Project: "myapp"}} {
		got, err := RecallMemory(l, scope, "zebra migration plan", 0, 0, 0, "", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(got, "in myapp") || !strings.Contains(got, "note to self") ||
			strings.Contains(got, "in otherapp") || strings.Contains(got, "bob's replica") {
			t.Errorf("scope %+v should return the project's fact and the account-wide one, nothing else:\n%s", scope, got)
		}
	}

	// On a server: alice's root holds a fact the Claude app saved with no
	// project and one in her shared project.
	aliceRoot := t.TempDir()
	alice := RequestScope{User: "alice@example.com", Root: aliceRoot}
	aliceDB, alicePath, release, err := cachedDB(l, alice)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, f := range []types.Fact{
		{Content: "quokka rollout, saved from the app", OwnerUser: "alice@example.com"},
		{Content: "quokka rollout, in team", Project: "team", OwnerUser: "alice@example.com"},
	} {
		f.ID, f.Source, f.Timestamp, f.CallerUser = types.NewFactID(), types.SourceUser, time.Now(), f.OwnerUser
		if err := aliceDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	markCacheDirty(alicePath)

	own := alice
	own.Project = "team"
	got, err := RecallMemory(l, own, "quokka rollout", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "saved from the app") || !strings.Contains(got, "in team") {
		t.Errorf("the owner's project scope should include her account-wide memory:\n%s", got)
	}

	bob := RequestScope{User: "bob@example.com", Root: aliceRoot, Project: "team", Owner: "alice@example.com", CrossUser: true}
	got, err = RecallMemory(l, bob, "quokka rollout", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "in team") || strings.Contains(got, "saved from the app") {
		t.Errorf("a teammate reading alice's project must not see her account-wide memory:\n%s", got)
	}
}

// Account-wide memory alone doesn't keep an auto-scoped read from
// broadening: when nothing in the project matches, recall retries across
// all projects and keeps the account-wide match too. An explicit project
// stays exact.
func TestRecallMemoryBroadensPastAccountWideMemory(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_DEFAULT_PROJECT", "myapp")
	t.Setenv("SHMEM_CALLER_USER", "alice@laptop")
	l := newTestLLM()

	memDB, path, release, err := cachedDB(l, RequestScope{})
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, f := range []types.Fact{
		{Content: "walrus deploy steps, in otherapp", Project: "otherapp"},
		{Content: "walrus deploy steps, note to self"},
	} {
		f.ID, f.Source, f.Timestamp = types.NewFactID(), types.SourceUser, time.Now()
		f.CallerUser, f.OwnerUser = "alice@laptop", "alice@laptop"
		if err := memDB.Store.Add(f); err != nil {
			t.Fatal(err)
		}
	}
	markCacheDirty(path)

	got, err := RecallMemory(l, RequestScope{}, "walrus deploy steps", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "broadened to all projects") || !strings.Contains(got, "in otherapp") ||
		!strings.Contains(got, "note to self") {
		t.Errorf("auto scope with only account-wide hits should broaden and keep them:\n%s", got)
	}

	got, err = RecallMemory(l, RequestScope{Project: "myapp"}, "walrus deploy steps", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "broadened") || strings.Contains(got, "in otherapp") || !strings.Contains(got, "note to self") {
		t.Errorf("an explicit project should stay exact, with account-wide memory:\n%s", got)
	}
}
