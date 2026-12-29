package mcpserver

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestSecurity_FactSizeLimitRejection(t *testing.T) {
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Exactly at limit should succeed
	atLimit := strings.Repeat("a", MaxFactSize)
	_, err := AddMemory(l, RequestScope{}, atLimit, "user", types.CallerIdentity{})
	if err != nil {
		t.Errorf("fact at exactly MaxFactSize should succeed, got: %v", err)
	}

	// One byte over limit should fail
	overLimit := strings.Repeat("b", MaxFactSize+1)
	_, err = AddMemory(l, RequestScope{}, overLimit, "user", types.CallerIdentity{})
	if err == nil {
		t.Error("fact over MaxFactSize should be rejected")
	}
	if err != nil && !strings.Contains(err.Error(), "too large") {
		t.Errorf("expected 'too large' error, got: %v", err)
	}
}

func TestSecurity_EmptyContentRejection(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Empty string
	_, err := AddMemory(l, RequestScope{}, "", "user", types.CallerIdentity{})
	if err == nil {
		t.Error("empty content should be rejected")
	}

	// Whitespace only
	_, err = AddMemory(l, RequestScope{}, "   \n\t  ", "user", types.CallerIdentity{})
	if err == nil {
		t.Error("whitespace-only content should be rejected")
	}
}

func TestSecurity_CallerIdentityStamping(t *testing.T) {
	closeCachesOnCleanup(t)
	tmp := t.TempDir()
	t.Setenv("SHMEM_TREE_PATH", tmp)
	t.Setenv("SHMEM_CALLER_USER", "")
	t.Setenv("SHMEM_CALLER_AGENT", "")

	l := newTestLLM()

	// Add with identity
	identity := types.CallerIdentity{User: "alice@macbook", Agent: "claude-code"}
	result, err := AddMemory(l, RequestScope{}, "Alice's secret memory", "user", identity)
	if err != nil {
		t.Fatalf("AddMemory with identity: %v", err)
	}
	if !strings.Contains(result, "Memory stored") {
		t.Errorf("expected 'Memory stored', got: %s", result)
	}

	// Add with different identity
	identity2 := types.CallerIdentity{User: "bob@workstation", Agent: "cursor"}
	result2, err := AddMemory(l, RequestScope{}, "Bob's public memory", "user", identity2)
	if err != nil {
		t.Fatalf("AddMemory with identity2: %v", err)
	}
	if !strings.Contains(result2, "facts=2") {
		t.Errorf("expected facts=2, got: %s", result2)
	}
}
