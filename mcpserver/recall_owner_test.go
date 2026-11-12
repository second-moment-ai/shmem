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

	hosted := othersLabel(RequestScope{User: "bob@example.com"}, nil)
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
	local := othersLabel(RequestScope{}, nil)
	if got := local(legacy); got != "user" {
		t.Errorf("own device-stamped fact labeled %q", got)
	}
	if got := local(alice); got != "user, from alice@example.com" {
		t.Errorf("teammate's fact labeled %q", got)
	}

	// No caller identity: nothing to tell apart, so no labels.
	t.Setenv("SHMEM_CALLER_USER", "")
	if got := othersLabel(RequestScope{}, nil)(alice); got != "user" {
		t.Errorf("label with no caller identity = %q", got)
	}
}

// With a display name known, recall names the person rather than
// printing their account.
func TestRecallLabelsUseDisplayNames(t *testing.T) {
	names := func(a string) string {
		if a == "u_8271@acme.embedded.example" {
			return "Dana Ruiz"
		}
		return ""
	}
	label := othersLabel(RequestScope{User: "bob@example.com"}, names)
	dana := types.Fact{Source: "user", OwnerUser: "u_8271@acme.embedded.example"}
	if got := label(dana); got != "user, from Dana Ruiz" {
		t.Errorf("named teammate labeled %q", got)
	}
	carol := types.Fact{Source: "user", OwnerUser: "carol@example.com"}
	if got := label(carol); got != "user, from carol@example.com" {
		t.Errorf("unnamed teammate labeled %q", got)
	}
}
