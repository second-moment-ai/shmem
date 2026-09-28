package sharing

import (
	"os"
	"path/filepath"
	"testing"
)

// stageHostedRoot points SHMEM_ROOT at a tempdir carrying a default
// remote and a sync state that caches the account for it — the hosted
// setup under which locally-inserted event facts must be account-owned.
func stageHostedRoot(t *testing.T, account string) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // keep remotes.Load away from the real ~/.shmem
	url := "https://shmem.example.com/mcp"
	remotesJSON := `{"version":1,"default":"origin","remotes":{"origin":{"url":"` + url + `","token":"tok"}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(remotesJSON), 0600); err != nil {
		t.Fatal(err)
	}
	syncDir := filepath.Join(root, ".sync")
	if err := os.MkdirAll(syncDir, 0700); err != nil {
		t.Fatal(err)
	}
	stateJSON := `{"remote_url":"` + url + `","account":"` + account + `"}`
	if err := os.WriteFile(filepath.Join(syncDir, "state.json"), []byte(stateJSON), 0600); err != nil {
		t.Fatal(err)
	}
	return root
}

// The local event insert happens on the raw MemoryDB inside withLocalDB
// — it never passes sync.InsertFact's account stamping — so the local
// copy must be stamped by stampEventOwner or every share mints one
// drifted fact (writer-is-owner with the device stamp).
func TestStampEventOwnerUsesCachedAccount(t *testing.T) {
	stageHostedRoot(t, "dan@example.com")
	p := Publisher{ActorUser: "dhaas@dan-mbp", ActorAgent: "test"}

	ev := p.stampEventOwner(p.buildEventFact("share", []string{"a", "b"}))
	if ev.OwnerUser != "dan@example.com" {
		t.Fatalf("local event fact owner = %q, want the cached account dan@example.com", ev.OwnerUser)
	}
	if ev.CallerUser != "dhaas@dan-mbp" {
		t.Fatalf("event fact caller = %q — the device stamp must be preserved", ev.CallerUser)
	}
}

// The wire copy must NOT carry a pre-stamped owner: the push path
// (canonicalAuthor) canonicalizes self-authored facts against the live
// account, and a stale cached account stamped here would read as
// someone else's fact and fail the server's self-attribution check.
func TestBuildEventFactLeavesWireOwnerEmpty(t *testing.T) {
	stageHostedRoot(t, "dan@example.com")
	p := Publisher{ActorUser: "dhaas@dan-mbp", ActorAgent: "test"}

	if f := p.buildEventFact("share", []string{"a"}); f.OwnerUser != "" {
		t.Fatalf("wire event fact owner = %q, want empty (canonicalized at push time)", f.OwnerUser)
	}
}

func TestStampEventOwnerLocalOnlyKeepsWriterIsOwner(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	p := Publisher{ActorUser: "dhaas@dan-mbp", ActorAgent: "test"}

	if ev := p.stampEventOwner(p.buildEventFact("unshare", []string{"a"})); ev.OwnerUser != "" {
		t.Fatalf("event fact owner = %q, want empty (store falls back to writer-is-owner)", ev.OwnerUser)
	}
}
