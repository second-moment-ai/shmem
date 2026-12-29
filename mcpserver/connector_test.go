package mcpserver

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestServerInstructionsSayWhichServerToUse(t *testing.T) {
	local := serverInstructions(false)
	if !strings.Contains(local, "shmem on this machine") || !strings.Contains(local, "rather than any shmem connector") {
		t.Errorf("local instructions should name themselves the one to use:\n%s", local)
	}
	if strings.Contains(local, "session_digest") {
		t.Errorf("local instructions should not ask for session_digest; hooks capture:\n%s", local)
	}
	hosted := serverInstructions(true)
	if !strings.Contains(hosted, "If a local shmem server is also connected, use that one instead") ||
		!strings.Contains(hosted, "session_digest") {
		t.Errorf("hosted instructions should defer to a local server and ask for session_digest:\n%s", hosted)
	}
}

func TestInstallURL(t *testing.T) {
	t.Setenv("SHMEM_INSTALL_URL", "")
	if got := installURL(); got != defaultInstallURL {
		t.Errorf("installURL() unset = %q, want %q", got, defaultInstallURL)
	}
	t.Setenv("SHMEM_INSTALL_URL", "https://get.example.com/shmem")
	if got := installURL(); got != "https://get.example.com/shmem" {
		t.Errorf("installURL() = %q, want SHMEM_INSTALL_URL", got)
	}
}

// A connector signed in to an account no machine has written to yet
// says where memory comes from, instead of "no memories".
func TestEmptyAccountPointsToInstall(t *testing.T) {
	isolateProjectEnv(t)
	t.Setenv("SHMEM_INSTALL_URL", "https://shmem.example.com/install")
	l := newTestLLM()
	want := "This shmem account has no memory yet. It fills as your coding agents work, on any computer with shmem installed (https://shmem.example.com/install) and signed in with this same email."

	alice := RequestScope{User: "alice@example.com", Root: t.TempDir()}
	got, err := RecallMemory(l, alice, "billing retries", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("recall on an empty account = %q, want %q", got, want)
	}
	got, err = AskMemory(l, alice, "what did I decide about billing retries?", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Errorf("ask on an empty account = %q, want %q", got, want)
	}

	// Once the account holds memory, a miss is an ordinary miss.
	memDB, path, release, err := cachedDB(l, alice)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if err := memDB.Store.Add(types.Fact{ID: types.NewFactID(), Content: "zebra rollout notes",
		Source: types.SourceUser, Timestamp: time.Now(), OwnerUser: alice.User}); err != nil {
		t.Fatal(err)
	}
	markCacheDirty(path)
	got, err = RecallMemory(l, alice, "quokka", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "no memory yet") {
		t.Errorf("a populated account should not get the empty-account answer: %q", got)
	}

	// A local store is never an account: an empty one stays quiet.
	got, err = RecallMemory(l, RequestScope{}, "billing retries", 0, 0, 0, "", "", "", "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got, "no memory yet") {
		t.Errorf("a local empty store should not get the account answer: %q", got)
	}
}
