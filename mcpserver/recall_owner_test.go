package mcpserver

import (
	"testing"

	"github.com/second-moment-ai/shmem/internal/types"
)

// Recall names whose memory a fact is when it isn't the caller's, so a
// teammate's "the user ..." doesn't read as the caller.
func TestRecallLabelsOthersFacts(t *testing.T) {
	alice := types.Fact{Source: "user", OwnerUser: "alice@example.com"}
	bob := types.Fact{Source: "llm", OwnerUser: "bob@example.com"}
	legacy := types.Fact{Source: "user", CallerUser: "bob@laptop"}
	unowned := types.Fact{Source: "user"}

	hosted := othersLabel(RequestScope{User: "bob@example.com"})
	for f, want := range map[*types.Fact]string{
		&alice:   "user, from alice@example.com",
		&bob:     "llm",
		&unowned: "user",
	} {
		if got := hosted(*f); got != want {
			t.Errorf("hosted label for %+v = %q, want %q", *f, got, want)
		}
	}

	// Locally the caller is the author stamp or the cached account.
	t.Setenv("SHMEM_ROOT", t.TempDir())
	t.Setenv("SHMEM_CALLER_USER", "bob@laptop")
	local := othersLabel(RequestScope{})
	if got := local(legacy); got != "user" {
		t.Errorf("own device-stamped fact labeled %q", got)
	}
	if got := local(alice); got != "user, from alice@example.com" {
		t.Errorf("teammate's fact labeled %q", got)
	}

	// No caller identity: nothing to tell apart, so no labels.
	t.Setenv("SHMEM_CALLER_USER", "")
	if got := othersLabel(RequestScope{})(alice); got != "user" {
		t.Errorf("label with no caller identity = %q", got)
	}
}
