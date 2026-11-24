package mcpserver

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

type shareLogRow struct {
	Actor  string `json:"actor"`
	Event  string `json:"event"`
	FactID string `json:"fact_id"`
	Target string `json:"target"`
}

func shareLogOf(t *testing.T, conn *remotedb.RemoteMemoryDB) []shareLogRow {
	t.Helper()
	var out struct {
		Log []shareLogRow `json:"log"`
	}
	if err := json.Unmarshal([]byte(call(t, conn, "share_log", nil)), &out); err != nil {
		t.Fatal(err)
	}
	return out.Log
}

// countLog counts the rows recording event on fact into target.
func countLog(rows []shareLogRow, event, fact, target string) int {
	n := 0
	for _, r := range rows {
		if r.Event == event && r.FactID == fact && r.Target == target {
			n++
		}
	}
	return n
}

// bobWritesIntoAliceTeam sets up alice's "team" with a read-write grant
// for bob, both accounts sharing.
func bobWritesIntoAliceTeam(t *testing.T) (alice, bob *remotedb.RemoteMemoryDB, aliceRoot string) {
	t.Helper()
	alice, bob, aliceRoot = accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, bob, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})
	return alice, bob, aliceRoot
}

// A share into another account's project is the sharer's act too: it
// shows in their own share log, not only in the project owner's.
func TestShareIntoAnotherAccountShowsInSharersLog(t *testing.T) {
	alice, bob, aliceRoot := bobWritesIntoAliceTeam(t)

	bobFact := factIDIn(t, call(t, bob, "add_memory", map[string]any{"content": "bob's note on the deploy window"}))
	call(t, bob, "share_facts", map[string]any{"fact_ids": []string{bobFact}, "to": "alice/team"})

	if n := countLog(shareLogOf(t, bob), "share", bobFact, "alice/team"); n != 1 {
		t.Fatalf("bob's share_log has %d share rows for %s → alice/team, want 1: %+v", n, bobFact, shareLogOf(t, bob))
	}
	for _, r := range shareLogOf(t, bob) {
		if r.FactID == bobFact && r.Actor != "bob" {
			t.Errorf("bob's row actor = %q, want bob", r.Actor)
		}
	}
	if n := countLog(shareLogOf(t, alice), "share", bobFact, "team"); n != 1 {
		t.Fatalf("alice's share_log has %d share rows for bob's fact → team, want 1: %+v", n, shareLogOf(t, alice))
	}

	call(t, bob, "unshare_facts", map[string]any{"fact_id": bobFact})
	if n := countLog(shareLogOf(t, bob), "unshare", bobFact, "alice/team"); n != 1 {
		t.Fatalf("bob's share_log has %d unshare rows for %s ⇸ alice/team, want 1: %+v", n, bobFact, shareLogOf(t, bob))
	}
	if n := countLog(shareLogOf(t, alice), "unshare", bobFact, "team"); n != 1 {
		t.Fatalf("alice's share_log has %d unshare rows for bob's fact, want 1", n)
	}

	// The records are bookkeeping, not memory: bob's reads never return
	// them, his fact still lives in his root, and nothing in his root
	// looks like a fact of alice's.
	for _, q := range []string{"share-event fact(s) by bob", "share bob"} {
		if got := call(t, bob, "recall_memory", map[string]any{"query": q}); strings.Contains(got, "[share-event]") {
			t.Errorf("bob's recall_memory %q returned a share event: %q", q, got)
		}
	}
	bobDB, err := db.Open(filepath.Join(filepath.Dir(aliceRoot), "bob", "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer bobDB.Close()
	all, err := bobDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	events := 0
	for _, f := range all {
		if f.Metadata["kind"] != "share-event" {
			continue
		}
		events++
		if f.Metadata[store.ViaKey] != "" || f.OwnerUser != "bob" || f.CallerUser != "bob" {
			t.Errorf("bob's copy of his event: via=%q owner=%q caller=%q; want his own, unmarked", f.Metadata[store.ViaKey], f.OwnerUser, f.CallerUser)
		}
		if store.AccountWide(f, "bob") {
			t.Errorf("bob's copy of his event counts as account-wide memory")
		}
	}
	if events != 2 {
		t.Errorf("bob's root holds %d share events, want 2 (share, unshare)", events)
	}
	stats, err := bobDB.Store.Stats("")
	total := 0
	for _, n := range stats {
		total += n
	}
	if err != nil || total != 1 {
		t.Errorf("bob's stats = %v (err %v); want only his one fact counted", stats, err)
	}
}

// A delete that retracts bob's fact from alice's project writes the
// unshare event there and records it in bob's log too.
func TestCrossUserDeleteRetractionShowsInSharersLog(t *testing.T) {
	alice, bob, _ := bobWritesIntoAliceTeam(t)

	bobFact := factIDIn(t, call(t, bob, "add_memory", map[string]any{"content": "bob's second deploy note"}))
	call(t, bob, "share_facts", map[string]any{"fact_ids": []string{bobFact}, "to": "alice/team"})
	if out := call(t, bob, "delete_memory", map[string]any{"fact_ids": []string{bobFact}, "project": "alice/team"}); !strings.Contains(out, "Retracted 1 fact") {
		t.Fatalf("bob's delete in alice/team = %q; want a retraction", out)
	}
	if n := countLog(shareLogOf(t, alice), "unshare", bobFact, "team"); n != 1 {
		t.Fatalf("alice's share_log has %d unshare rows for bob's fact, want 1", n)
	}
	if n := countLog(shareLogOf(t, bob), "unshare", bobFact, "alice/team"); n != 1 {
		t.Fatalf("bob's share_log has %d unshare rows for %s ⇸ alice/team, want 1: %+v", n, bobFact, shareLogOf(t, bob))
	}
}

// The sharer's copy is best-effort: once the event is in the project's
// root the share has happened, so failing to record it in the sharer's
// own root never fails the share.
func TestSharerLogFailureDoesNotFailTheShare(t *testing.T) {
	alice, bob, _ := bobWritesIntoAliceTeam(t)
	orig := writeSharerCopy
	t.Cleanup(func() { writeSharerCopy = orig })
	writeSharerCopy = func(llm.LLM, RequestScope, string, types.Fact) error {
		return errors.New("injected own-root failure")
	}

	bobFact := factIDIn(t, call(t, bob, "add_memory", map[string]any{"content": "bob's third deploy note"}))
	if out := call(t, bob, "share_facts", map[string]any{"fact_ids": []string{bobFact}, "to": "alice/team"}); !strings.Contains(out, "Shared 1 fact") {
		t.Fatalf("share_facts = %q; want the share to stand", out)
	}
	if n := countLog(shareLogOf(t, alice), "share", bobFact, "team"); n != 1 {
		t.Fatalf("alice's share_log has %d rows for the share, want 1", n)
	}
	if n := countLog(shareLogOf(t, bob), "share", bobFact, "alice/team"); n != 0 {
		t.Fatalf("bob's share_log has %d rows though recording failed", n)
	}
}
