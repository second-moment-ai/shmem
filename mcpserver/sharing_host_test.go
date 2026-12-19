package mcpserver

import (
	"bytes"
	"errors"
	"github.com/second-moment-ai/shmem/internal/projects"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// sharingAccounts sets up alice and bob on a server with sharing on, both
// opted in, and bob in a group alice granted rw on her "team" project.
func sharingAccounts(t *testing.T) (alice, bob sharingWorkspace) {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	shmemRoot, aliceRoot, bobRoot := setupTestUsers(t)
	mkTestProject(t, aliceRoot, "team")
	if err := permissions.CreateGroup(shmemRoot, "alice", "crew"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.InviteToGroup(shmemRoot, "alice", "alice/crew", "bob"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.AcceptInvitation(shmemRoot, "bob", "alice/crew"); err != nil {
		t.Fatal(err)
	}
	if err := permissions.SaveProjectPermissions(filepath.Join(aliceRoot, "projects", "team"), &permissions.ProjectPermissions{
		Owner:  "alice",
		Grants: []permissions.Grant{{Group: "alice/crew", Perms: permissions.PermRW}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{aliceRoot, bobRoot} {
		if err := staging.SetAccountSharing(root, true); err != nil {
			t.Fatal(err)
		}
	}
	var err error
	if alice, err = accountWorkspace(RequestScope{Root: aliceRoot, User: "alice"}, "test-agent"); err != nil {
		t.Fatal(err)
	}
	if bob, err = accountWorkspace(RequestScope{Root: bobRoot, User: "bob"}, "test-agent"); err != nil {
		t.Fatal(err)
	}
	return alice, bob
}

func openRoot(t *testing.T, ws sharingWorkspace) *db.MemoryDB {
	t.Helper()
	memDB, err := db.Open(ws.DBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	return memDB
}

func inProject(t *testing.T, ws sharingWorkspace, id types.FactID, project string) bool {
	t.Helper()
	ms, err := openRoot(t, ws).Store.MembershipsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Project == project {
			return true
		}
	}
	return false
}

func TestAccountSharesIntoOwnProject(t *testing.T) {
	alice, _ := sharingAccounts(t)
	id := addTestFact(t, alice.Scope, "we pin the release to the tag", "alice@laptop")

	res, err := alice.Pub.Share([]string{string(id)}, "team")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if res.GrantWarning != "" {
		t.Errorf("team has a grant; got warning %q", res.GrantWarning)
	}
	if !inProject(t, alice, id, "team") {
		t.Fatal("the fact should be in alice's team project on the server")
	}
	log, err := alice.Pub.ShareLog("team", time.Time{}, false)
	if err != nil || len(log) != 1 || log[0].Event != "share" || log[0].Person != "alice" {
		t.Fatalf("share log = %+v, %v; want one share by alice", log, err)
	}
	// The ledger is the account's, in its root.
	ledger, err := shares.Open(alice.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	active, _ := ledger.ActiveShares()
	if len(active) != 1 || active[0].ActorUser != "alice" {
		t.Fatalf("ledger = %+v; want one entry by alice", active)
	}

	// Unshare reverses it, again in-process.
	if _, err := alice.Pub.Unshare([]string{string(id)}, "team"); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	if inProject(t, alice, id, "team") {
		t.Error("unshare should remove the membership")
	}
}

func TestAccountSharesIntoCoWritableSpace(t *testing.T) {
	alice, bob := sharingAccounts(t)
	// A fact bob pushed from a device: device-qualified stamp, the
	// account as owner.
	id := types.NewFactID()
	memDB := openRoot(t, bob)
	if _, err := memDB.InsertFact(types.Fact{
		ID: id, Content: "bob's finding", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "bob@desk", OwnerUser: "bob",
	}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()

	if _, err := bob.Pub.Share([]string{string(id)}, "alice/team"); err != nil {
		t.Fatalf("share into alice/team: %v", err)
	}
	if !inProject(t, alice, id, "team") {
		t.Fatal("bob's fact should be in alice's team project")
	}
	got, err := openRoot(t, alice).Store.Get(id)
	if err != nil || got == nil {
		t.Fatalf("alice's root should hold the bytes: %v", err)
	}
	if got.CallerUser != "bob" || got.OwnerUser != "bob" || got.Metadata[store.AuthorStampKey] != "bob@desk" {
		t.Errorf("author = %q/%q stamp %q; want bob/bob with bob@desk kept as provenance",
			got.CallerUser, got.OwnerUser, got.Metadata[store.AuthorStampKey])
	}
	if got.Metadata[store.ViaKey] == "" {
		t.Error("bob's fact in alice's root is a replica and must be marked")
	}
	if inProject(t, bob, id, "alice/team") {
		t.Error("the server keeps no foreign-ref mirror in bob's root")
	}
	// Bob still finds where he placed it, from his ledger, confirmed
	// against alice's root: unshare_facts and share_show need it.
	ms, err := bob.Pub.SharesOf(string(id))
	if err != nil || len(ms) != 1 || ms[0].Project != "alice/team" {
		t.Fatalf("bob's placements = %+v, %v; want alice/team", ms, err)
	}

	if _, err := bob.Pub.Unshare([]string{string(id)}, "alice/team"); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	if got, _ := openRoot(t, alice).Store.Get(id); got != nil {
		t.Error("the replica should leave alice's root with its last membership")
	}
	if ms, _ := bob.Pub.SharesOf(string(id)); len(ms) != 0 {
		t.Errorf("after the unshare bob's placements = %+v; want none", ms)
	}
}

func TestOptOutHoldsWhileTheServerIsOff(t *testing.T) {
	alice, _ := sharingAccounts(t)
	t.Setenv("SHMEM_SHARING", "")
	if _, err := setSharing(alice.Scope, "test", false, false); err != nil {
		t.Fatalf("opting out with the server off: %v", err)
	}
	if staging.AccountSharingEnabled(alice.Root()) {
		t.Fatal("the opt-out should be recorded")
	}
	if _, err := setSharing(alice.Scope, "test", true, false); !errors.Is(err, errServerSharingOff) {
		t.Fatalf("opting in with the server off: err = %v", err)
	}
}

// if_unset carries a setting over only to an account that has none: a
// choice the user already made on the server stands.
func TestSetSharingIfUnset(t *testing.T) {
	sharingAccounts(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	solo := RequestScope{User: "solo"}
	if res, err := setSharing(solo, "test", true, true); err != nil || !res.Enabled || !res.Changed {
		t.Fatalf("unset account: %+v, %v; want turned on", res, err)
	}
	if _, err := setSharing(solo, "test", false, false); err != nil {
		t.Fatal(err)
	}
	res, err := setSharing(solo, "test", true, true)
	if err != nil || res.Enabled || res.Changed {
		t.Fatalf("after the user turned it off: %+v, %v; want left off", res, err)
	}
	if staging.AccountSharingEnabled(rootOf(solo)) {
		t.Error("if_unset must not override the user's opt-out")
	}

	// On for the account while the operator has sharing off: not "on".
	if _, err := setSharing(solo, "test", true, false); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHMEM_SHARING", "")
	if _, err := setSharing(solo, "test", true, true); !errors.Is(err, errServerSharingOff) {
		t.Errorf("if_unset with the server off: err = %v; want errServerSharingOff", err)
	}
}

// SHMEM_ACCOUNT_SHARING=on starts an account that has never chosen with
// sharing on; an opt-out still holds, and if_unset still records.
func TestOperatorStartsAccountsWithSharingOn(t *testing.T) {
	sharingAccounts(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	solo := RequestScope{User: "solo"}
	if staging.AccountSharingEnabled(rootOf(solo)) {
		t.Fatal("without SHMEM_ACCOUNT_SHARING an unset account is off")
	}
	t.Setenv("SHMEM_ACCOUNT_SHARING", "on")
	if enabled, set := staging.AccountSharing(rootOf(solo)); !enabled || set {
		t.Fatalf("AccountSharing = %v, %v; want on and unset", enabled, set)
	}
	if _, err := workspaceForScope(solo, "test"); err != nil {
		t.Fatalf("sharing workspace for a defaulted account: %v", err)
	}
	if _, err := setSharing(solo, "test", false, false); err != nil {
		t.Fatal(err)
	}
	if staging.AccountSharingEnabled(rootOf(solo)) {
		t.Error("the user's opt-out must hold over the operator's default")
	}
}

// A setting that can't be read is not taken for unset.
func TestUnreadableSettingIsNotUnset(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(filepath.Join(root, "sharing.json"), 0700); err != nil { // reading it fails
		t.Fatal(err)
	}
	if enabled, set := staging.AccountSharing(root); enabled || !set {
		t.Errorf("AccountSharing = %v, %v; want off and set", enabled, set)
	}
}

func TestAccountWithoutARootUsesTheServers(t *testing.T) {
	sharingAccounts(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	if _, err := setSharing(RequestScope{User: "solo"}, "test", true, false); err != nil {
		t.Fatal(err)
	}
	ws, err := workspaceForScope(RequestScope{User: "solo"}, "")
	if err != nil || ws.Root() != root {
		t.Fatalf("workspace = %q, %v; want the server root %q", ws.Root(), err, root)
	}
}

func TestAccountCannotShareWithoutGrant(t *testing.T) {
	alice, bob := sharingAccounts(t)
	id := addTestFact(t, alice.Scope, "private note", "alice")
	mkTestProject(t, bob.Root(), "solo")
	_, err := alice.Pub.Share([]string{string(id)}, "bob/solo")
	if !errors.Is(err, permissions.ErrPermissionDenied) {
		t.Fatalf("share into a space without a grant: err = %v, want permission denied", err)
	}
}

func TestSharingWorkspaceGates(t *testing.T) {
	alice, _ := sharingAccounts(t)
	check := func(want error) {
		t.Helper()
		if _, err := workspaceForScope(RequestScope{Root: alice.Root(), User: "alice"}, ""); !errors.Is(err, want) {
			t.Errorf("gate = %v, want %v", err, want)
		}
	}
	check(nil)

	if err := staging.SetAccountSharing(alice.Root(), false); err != nil {
		t.Fatal(err)
	}
	check(staging.ErrAccountSharingOff)

	t.Setenv("SHMEM_SHARING", "")
	check(errServerSharingOff)
}

func TestScanGathersDeviceFactsForTheAccount(t *testing.T) {
	alice, _ := sharingAccounts(t)
	memDB := openRoot(t, alice)
	for i, f := range []types.Fact{
		{Content: "from a device", CallerUser: "alice@laptop", OwnerUser: "alice"},
		{Content: "from MCP", CallerUser: "alice"},
		{Content: "someone else's", CallerUser: "carol", OwnerUser: "carol"},
	} {
		f.ID = types.NewFactID()
		f.Source = types.SourceUser
		f.Timestamp = time.Now().Add(time.Duration(i) * time.Second)
		if _, err := memDB.InsertFact(f); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	facts, err := staging.GatherFacts(alice.DBPath(), time.Now().Add(-time.Hour), 100, "", "alice")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range facts {
		got = append(got, f.Content)
	}
	if strings.Join(got, "|") != "from a device|from MCP" {
		t.Errorf("gathered %q; want alice's two facts", got)
	}
}

func TestAccountShareStatusResolvesRosterInProcess(t *testing.T) {
	alice, _ := sharingAccounts(t)
	id := addTestFact(t, alice.Scope, "roster check", "alice")
	if _, err := alice.Pub.Share([]string{string(id)}, "team"); err != nil {
		t.Fatal(err)
	}
	sum, err := shareStatusFor(alice)
	if err != nil {
		t.Fatal(err)
	}
	for _, sp := range sum.Spaces {
		if sp.Target != "team" {
			continue
		}
		if !sp.RosterComplete || sp.Shared != 1 {
			t.Fatalf("team = %+v; want a complete roster and one share", sp)
		}
		for _, p := range sp.People {
			if p.ID == "bob" && p.Reader {
				return
			}
		}
		t.Fatalf("team people = %+v; want bob as a reader", sp.People)
	}
	t.Fatalf("no team space in %+v", sum.Spaces)
}

// Pending nominations moved from a machine keep their ids, share only
// facts the account holds, and import once.
func TestImportPendingNominations(t *testing.T) {
	alice, _ := sharingAccounts(t)
	held := string(addTestFact(t, alice.Scope, "a draft worth sharing", "alice"))
	items := []staging.Item{
		{ID: "n-0000000a", Title: "held", SourceIDs: []string{held, "not-here"}, DistilledID: "not-here-either", Target: "team"},
		{ID: "n-0000000b", Title: "nothing held", SourceIDs: []string{"not-here"}},
		// A redacted span whose stand-in isn't here must not ship its
		// span instead.
		{ID: "n-0000000c", Title: "redacted elsewhere", SourceIDs: []string{held}, ShipIDs: []string{"stand-in-not-here"}},
	}
	got, err := heldHere(alice, items)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || len(got[0].SourceIDs) != 1 || got[0].SourceIDs[0] != held || got[0].DistilledID != "" {
		t.Fatalf("heldHere = %+v; want the held fact's span, undistilled", got)
	}
	for want := 1; want >= 0; want-- {
		if n, err := staging.ImportPending(alice.Root(), got); err != nil || n != want {
			t.Fatalf("ImportPending = %d, %v; want %d", n, err, want)
		}
	}
	ib, err := staging.Open(alice.Root())
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Close()
	if it, err := ib.Get("n-0000000a"); err != nil || it.Status != staging.StatusStaged {
		t.Errorf("imported nomination = %+v, %v; want staged under its id", it, err)
	}
}

// A share notice names nominations, so unshare takes a shared
// nomination's id: its distilled fact, else its span's head.
func TestSharedFactOfANomination(t *testing.T) {
	root := t.TempDir()
	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "span", SourceIDs: []string{"f1", "f2"}, Status: staging.StatusShared})
	ib.Add(staging.Item{ID: "n-00000002", Title: "distilled", SourceIDs: []string{"f3"}, DistilledID: "d1", Status: staging.StatusShared})
	ib.Add(staging.Item{ID: "n-00000003", Title: "pending", SourceIDs: []string{"f4"}})
	ib.Add(staging.Item{ID: "n-00000004", Title: "auto", SourceIDs: []string{"f5"}, Status: staging.StatusAutoShared})
	ib.Add(staging.Item{ID: "n-00000005", Title: "redacted", SourceIDs: []string{"f6"}, Status: staging.StatusShared})
	ib.SetPlaced("n-00000005", "r1")
	ib.Close()
	for id, want := range map[string]string{"n-00000001": "f1", "n-00000002": "d1", "n-00000003": "", "n-00000004": "f5", "n-00000005": "r1"} {
		if got, err := sharedFactOf(root, id); err != nil || got != want {
			t.Errorf("sharedFactOf(%s) = %q, %v; want %q", id, got, err, want)
		}
	}
}

// A local shmem-mcp delivers the inbox on reads, without waiting on a
// fetch, and not at all under SHMEM_SCAN=off.
func TestRelayedNoticeDeliversTheInbox(t *testing.T) {
	t.Setenv("SHMEM_ROOT", t.TempDir())
	localSyncEnabled.Store(true)
	t.Cleanup(func() { localSyncEnabled.Store(false) })
	shareclient.AddNotice("sharing is now on for your account")

	t.Setenv("SHMEM_SCAN", "off")
	if got := relayedNotice(); got != "" {
		t.Errorf("with SHMEM_SCAN=off = %q; want nothing", got)
	}
	t.Setenv("SHMEM_SCAN", "")
	if got := relayedNotice(); !strings.Contains(got, "NOTICE for the user") || !strings.Contains(got, "now on for your account") {
		t.Errorf("relayedNotice = %q; want the notice", got)
	}
}

// A change to the setting is logged with who made it, and the file keeps
// the setting it replaced.
func TestSetSharingLeavesATrace(t *testing.T) {
	sharingAccounts(t)
	t.Setenv("SHMEM_ROOT", t.TempDir())
	solo := RequestScope{User: "solo"}
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	if _, err := setSharing(solo, "cli", true, true); err != nil {
		t.Fatal(err)
	}
	if _, err := setSharing(solo, "claude.ai", false, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`sharing for solo set on (was unset (default off)) by agent "cli", carried over (if_unset)`,
		`sharing for solo set off (was on) by agent "claude.ai"`,
	} {
		if !strings.Contains(logged.String(), want) {
			t.Errorf("log %q; want a line containing %q", logged.String(), want)
		}
	}
	data, _, err := projects.ReadAccountStateAt(rootOf(solo), "sharing.json")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"previous":true`) {
		t.Errorf("sharing.json = %s; want the replaced setting kept", data)
	}
}
