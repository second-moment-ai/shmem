package mcpserver

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/serverauth/keysfile"
)

// accountClients starts a server with sharing offered and two accounts,
// returning a connected client for each.
func accountClients(t *testing.T) (alice, bob *remotedb.RemoteMemoryDB, aliceRoot string) {
	t.Helper()
	isolateProjectEnv(t)
	t.Setenv("SHMEM_SHARING", "on")
	users := t.TempDir()
	aliceRoot = filepath.Join(users, "alice")
	srv, _ := authHTTPServer(t, nil, map[string]keysfile.Entry{
		"alice-token": {User: "alice", Root: aliceRoot},
		"bob-token":   {User: "bob", Root: filepath.Join(users, "bob")},
	})
	connect := func(token string) *remotedb.RemoteMemoryDB {
		conn, err := remotedb.New(context.Background(), remotedb.Config{URL: srv.URL + "/mcp", Token: token})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { conn.Close() })
		return conn
	}
	return connect("alice-token"), connect("bob-token"), aliceRoot
}

func call(t *testing.T, conn *remotedb.RemoteMemoryDB, tool string, args map[string]any) string {
	t.Helper()
	out, err := conn.CallTool(context.Background(), tool, args)
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	return out
}

func TestAccountSharingOverHTTP(t *testing.T) {
	alice, bob, _ := accountClients(t)
	ctx := context.Background()

	// Off until the account turns it on.
	if _, err := alice.CallTool(ctx, "scan_shares", nil); err == nil || !strings.Contains(err.Error(), "set_sharing") {
		t.Fatalf("scan_shares before opting in: err = %v, want a pointer to set_sharing", err)
	}
	call(t, alice, "set_sharing", map[string]any{"enabled": true})

	// Alice grants bob read on her team project.
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "invite_to_group", map[string]any{"group": "alice/crew", "user": "bob"})
	call(t, bob, "accept_invitation", map[string]any{"group": "alice/crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})

	added := call(t, alice, "add_memory", map[string]any{"content": "the deploy runs from the release tag"})
	id := factIDIn(t, added)

	out := call(t, alice, "share_facts", map[string]any{"fact_ids": []string{id}, "to": "team"})
	if !strings.Contains(out, "Shared 1 fact") {
		t.Fatalf("share_facts = %q", out)
	}
	// Bob reads it through the grant.
	if got := call(t, bob, "recall_memory", map[string]any{"query": "deploy release tag", "project": "alice/team"}); !strings.Contains(got, "release tag") {
		t.Fatalf("bob's recall = %q; want alice's shared fact", got)
	}

	var status struct {
		Spaces []struct {
			Target string `json:"target"`
			Shared int    `json:"shared"`
		} `json:"spaces"`
	}
	if err := json.Unmarshal([]byte(call(t, alice, "share_status", nil)), &status); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, sp := range status.Spaces {
		found = found || (sp.Target == "team" && sp.Shared == 1)
	}
	if !found {
		t.Fatalf("share_status spaces = %+v; want team with one share", status.Spaces)
	}

	// Bob, with read access only, can't share into alice's space; with a
	// write grant he can, and can retract it again.
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "rw"})
	call(t, bob, "set_sharing", map[string]any{"enabled": true})
	bobFact := factIDIn(t, call(t, bob, "add_memory", map[string]any{"content": "bob's note on the deploy"}))
	call(t, bob, "share_facts", map[string]any{"fact_ids": []string{bobFact}, "to": "alice/team"})
	if out := call(t, bob, "unshare_facts", map[string]any{"fact_id": bobFact}); !strings.Contains(out, "Unshared 1 fact") {
		t.Fatalf("bob's unshare of his fact in alice/team = %q", out)
	}

	// Turned off, sharing shares nothing new, but alice still sees and
	// retracts what she shared.
	call(t, alice, "set_sharing", map[string]any{"enabled": false})
	if _, err := alice.CallTool(ctx, "share_facts", map[string]any{"fact_ids": []string{id}, "to": "team"}); err == nil {
		t.Fatal("share_facts with sharing off: want a refusal")
	}
	if out := call(t, alice, "share_status", nil); !strings.Contains(out, `"sharing_off": true`) {
		t.Fatalf("share_status with sharing off = %q; want sharing_off", out)
	}
	if out := call(t, alice, "share_log", nil); !strings.Contains(out, id) {
		t.Fatalf("share_log with sharing off = %q; want the share", out)
	}
	out = call(t, alice, "unshare_facts", map[string]any{"fact_id": id})
	if !strings.Contains(out, "Unshared 1 fact") {
		t.Fatalf("unshare_facts = %q", out)
	}
	if got := call(t, bob, "recall_memory", map[string]any{"query": "deploy release tag", "project": "alice/team"}); strings.Contains(got, "release tag") {
		t.Fatalf("bob still sees the retracted fact: %q", got)
	}
}

// factIDIn pulls the stored fact id out of an add_memory result.
func factIDIn(t *testing.T, result string) string {
	t.Helper()
	i := strings.Index(result, "id=")
	if i < 0 {
		t.Fatalf("no id in %q", result)
	}
	id := result[i+3:]
	if j := strings.IndexAny(id, ",) \n"); j >= 0 {
		id = id[:j]
	}
	return id
}

func TestEditedDistillationKeepsItsProvenance(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	id := factIDIn(t, call(t, alice, "add_memory", map[string]any{
		"content": "# Outcome\n\nThe draft", "metadata": map[string]string{"distilled_from": "s1,s2"},
	}))
	var res ShareResult
	if _, err := alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
		"fact_ids": []string{id}, "to": "team", "edited_content": "# Outcome\n\nThe revision",
	}, &res); err != nil || len(res.FactIDs) != 1 {
		t.Fatalf("share_facts = %+v, %v", res, err)
	}
	memDB, err := db.Open(filepath.Join(aliceRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	got, err := memDB.Store.Get(types.FactID(res.FactIDs[0]))
	if err != nil || got == nil || got.Metadata["distilled_from"] != "s1,s2" {
		t.Fatalf("revision = %+v, %v; want the draft's distilled_from", got, err)
	}
	// It names the draft it stands in for under both names of the key,
	// so a release that reads only edited_from still links them.
	if got.Metadata[types.MetaEditedFrom] != id || got.Metadata[types.LegacyMetaEditedFrom] != id {
		t.Errorf("revision metadata = %v, want the draft %s under both edited_from keys", got.Metadata, id)
	}
}

// An edited redacted nomination records the span's own facts as its
// provenance, not the stand-ins it would have shipped.
func TestEditedRedactionRecordsItsSources(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "first part"}))
	b := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "second part, Acme"}))
	stand := factIDIn(t, call(t, alice, "add_memory", map[string]any{
		"content": "second part, [client]", "metadata": map[string]string{"distilled_from": b, "redacted_by": "share-redaction"},
	}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "two parts", SourceIDs: []string{a, b}, ShipIDs: []string{a, stand}, Form: staging.FormRedact})
	ib.Close()
	var res ShareResult
	if _, err := alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
		"nomination_id": "n-00000001", "to": "team", "edited_content": "the revision",
	}, &res); err != nil || len(res.FactIDs) != 1 {
		t.Fatalf("share_facts = %+v, %v", res, err)
	}
	memDB, err := db.Open(filepath.Join(aliceRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	got, err := memDB.Store.Get(types.FactID(res.FactIDs[0]))
	if err != nil || got == nil || got.Metadata["distilled_from"] != a+","+b {
		t.Fatalf("revision = %+v, %v; want distilled_from %s,%s", got, err, a, b)
	}
}

func TestShareShowListsANominationsFacts(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "first part"}))
	b := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "second part"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "two parts", SourceIDs: []string{a, b}})
	ib.Close()
	var v struct {
		FactIDs []string `json:"fact_ids"`
		Facts   []struct {
			Content string `json:"content"`
			Source  string `json:"source"`
			Call    *bool  `json:"call"`
		} `json:"facts"`
	}
	if err := json.Unmarshal([]byte(call(t, alice, "share_show", map[string]any{"fact_id": "n-00000001"})), &v); err != nil {
		t.Fatal(err)
	}
	if len(v.FactIDs) != 2 || len(v.Facts) != 2 || v.Facts[0].Content != "first part" || v.Facts[0].Source == "" || v.Facts[0].Call == nil || *v.Facts[0].Call {
		t.Fatalf("share_show = %+v; want both facts, one by one", v)
	}
}

// An edited share places a fact the nomination doesn't name; unsharing
// by the nomination's id still retracts it.
func TestUnshareAnEditedNominationByItsID(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "the original"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "edited", SourceIDs: []string{a}})
	ib.Close()
	var res ShareResult
	if _, err := alice.CallToolStructured(context.Background(), "share_facts", map[string]any{
		"nomination_id": "n-00000001", "to": "team", "edited_content": "the revision",
	}, &res); err != nil || len(res.FactIDs) != 1 || res.FactIDs[0] == a {
		t.Fatalf("share_facts = %+v, %v; want a minted revision", res, err)
	}
	if out := call(t, alice, "unshare_facts", map[string]any{"fact_id": "n-00000001"}); !strings.Contains(out, "Unshared 1 fact") {
		t.Fatalf("unshare_facts by n-id = %q; want the revision retracted", out)
	}
}

// share_status lists what share-mode rules auto-shared in the window.
func TestShareStatusListsAutoShares(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "an auto-share", SourceIDs: []string{"f1"}, Status: staging.StatusAutoShared})
	ib.Close()
	if out := call(t, alice, "share_status", nil); !strings.Contains(out, `"auto_shared"`) || !strings.Contains(out, "an auto-share") {
		t.Fatalf("share_status = %q; want the auto-share", out)
	}
}

// forget_nomination clears what awaits review on the account's
// workspace, leaving shared and discarded nominations, and works while
// the account has sharing off.
func TestForgetNominationOverHTTP(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	ctx := context.Background()
	call(t, alice, "set_sharing", map[string]any{"enabled": true})

	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []staging.Item{
		{ID: "n-one", Title: "one", SourceIDs: []string{"a"}},
		{ID: "n-two", Title: "two", SourceIDs: []string{"b"}},
		{ID: "n-three", Title: "three", SourceIDs: []string{"c"}},
		{ID: "n-no", Title: "turned down", SourceIDs: []string{"d"}, Status: staging.StatusDiscarded},
		{ID: "n-out", Title: "shared", SourceIDs: []string{"e"}, Status: staging.StatusShared},
	} {
		if ok, err := ib.Add(it); err != nil || !ok {
			t.Fatalf("add %s: %v %v", it.ID, ok, err)
		}
	}
	ib.Close()
	statuses := func() map[string]string {
		t.Helper()
		ib, err := staging.Open(aliceRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer ib.Close()
		items, _ := ib.List("")
		out := map[string]string{}
		for _, it := range items {
			out[it.ID] = it.Status
		}
		return out
	}

	if out := call(t, alice, "forget_nomination", map[string]any{"nomination_ids": []string{"n-one"}}); !strings.Contains(out, "Forgot n-one") {
		t.Fatalf("forget one = %q", out)
	}
	if _, err := alice.CallTool(ctx, "forget_nomination", map[string]any{"nomination_ids": []string{"n-out"}}); err == nil || !strings.Contains(err.Error(), "already shared") {
		t.Fatalf("forgetting a shared nomination: err = %v, want a refusal", err)
	}

	// The dry run a client confirms with, then the real thing, each with
	// a result the CLI reads.
	var res staging.ForgetResult
	if _, err := alice.CallToolStructured(ctx, "forget_nomination", map[string]any{"all": true, "dry_run": true}, &res); err != nil {
		t.Fatal(err)
	}
	if len(res.Forgotten) != 2 || !res.DryRun || len(statuses()) != 4 {
		t.Fatalf("dry run = %+v, staging %v", res, statuses())
	}
	// Forgetting shares nothing, so it works with sharing off for the
	// account, as discard does.
	call(t, alice, "set_sharing", map[string]any{"enabled": false})
	res = staging.ForgetResult{}
	if _, err := alice.CallToolStructured(ctx, "forget_nomination", map[string]any{"all": true}, &res); err != nil {
		t.Fatal(err)
	}
	got := statuses()
	if len(res.Forgotten) != 2 || len(got) != 2 || got["n-no"] != staging.StatusDiscarded || got["n-out"] != staging.StatusShared {
		t.Fatalf("forget all = %+v, staging %v; want only the discarded and the shared one left", res, got)
	}
	if out := call(t, alice, "forget_nomination", map[string]any{"all": true, "include_discarded": true}); !strings.Contains(out, "Forgot n-no") {
		t.Fatalf("forget discarded = %q", out)
	}
	if got := statuses(); len(got) != 1 || got["n-out"] != staging.StatusShared {
		t.Fatalf("staging = %v; the shared nomination must stay", got)
	}
	if out := call(t, alice, "share_log", map[string]any{"include_private": true}); strings.Count(out, `"forget"`) != 4 {
		t.Errorf("share_log with private judgments = %s; want the four forgets", out)
	}
}

// share_show with to previews a nomination at a target other than its
// own, and refuses a foreign target the server doesn't list before
// anything is shared.
func TestShareShowPreviewsANominationAtAnotherTarget(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a decision"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "one fact", SourceIDs: []string{a}, Target: "notes"})
	ib.Close()

	var v struct {
		Target          string `json:"target"`
		PreviewedTarget string `json:"previewed_target"`
		Facts           []struct {
			Content string `json:"content"`
		} `json:"facts"`
	}
	if err := json.Unmarshal([]byte(call(t, alice, "share_show", map[string]any{"fact_id": "n-00000001", "to": "team"})), &v); err != nil {
		t.Fatal(err)
	}
	if v.Target != "notes" || v.PreviewedTarget != "team" || len(v.Facts) != 1 || v.Facts[0].Content != "a decision" {
		t.Fatalf("share_show to team = %+v; want the fact previewed at team, the nomination still aimed at notes", v)
	}

	ctx := context.Background()
	if _, err := alice.CallTool(ctx, "share_show", map[string]any{"fact_id": "n-00000001", "to": "carol/nowhere"}); err == nil || !strings.Contains(err.Error(), "unknown on the server") {
		t.Fatalf("share_show to an unknown space: err = %v; want it refused as unknown", err)
	}
	if _, err := alice.CallTool(ctx, "share_show", map[string]any{"fact_id": a, "to": "team"}); err == nil || !strings.Contains(err.Error(), "only to a nomination") {
		t.Fatalf("share_show to with a fact id: err = %v; want it refused", err)
	}
}

// unshare_facts with restage undoes sharing a nomination: what it placed
// leaves the space, and the nomination is back in review, so it can be
// shared again.
func TestUnshareRestagesANomination(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	ctx := context.Background()
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a decision"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "one fact", SourceIDs: []string{a}})
	ib.Close()
	status := func() string {
		ib, err := staging.Open(aliceRoot)
		if err != nil {
			t.Fatal(err)
		}
		defer ib.Close()
		it, err := ib.Get("n-00000001")
		if err != nil {
			t.Fatal(err)
		}
		return it.Status
	}

	share := func() {
		t.Helper()
		var res ShareResult
		if _, err := alice.CallToolStructured(ctx, "share_facts", map[string]any{"nomination_id": "n-00000001", "to": "team"}, &res); err != nil || len(res.FactIDs) != 1 {
			t.Fatalf("share_facts = %+v, %v", res, err)
		}
	}
	share()
	if s := status(); s != staging.StatusShared {
		t.Fatalf("after share: status %q", s)
	}
	var un UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001", "restage": true}, &un); err != nil {
		t.Fatal(err)
	}
	if !un.Restaged || un.Unshared != 1 {
		t.Fatalf("unshare_facts restage = %+v; want 1 unshared and the nomination restaged", un)
	}
	if s := status(); s != staging.StatusStaged {
		t.Fatalf("after unshare with restage: status %q, want %q", s, staging.StatusStaged)
	}
	share() // back in review, so it shares again

	if _, err := alice.CallTool(ctx, "unshare_facts", map[string]any{"fact_id": a, "restage": true}); err == nil || !strings.Contains(err.Error(), "only to a nomination") {
		t.Fatalf("restage with a fact id: err = %v; want it refused", err)
	}
	// Without restage, unsharing leaves the nomination decided.
	var plain UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001"}, &plain); err != nil || plain.Restaged {
		t.Fatalf("unshare without restage = %+v, %v", plain, err)
	}
	if s := status(); s != staging.StatusShared {
		t.Fatalf("after a plain unshare: status %q, want it still shared", s)
	}
	// Already retracted: restage only returns it to review.
	var again UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001", "restage": true}, &again); err != nil || !again.Restaged {
		t.Fatalf("restage after a plain unshare = %+v, %v; want it back in review", again, err)
	}
	if s := status(); s != staging.StatusStaged {
		t.Fatalf("after restaging a retracted nomination: status %q", s)
	}

	// The same fact in another space through its own share: undoing the
	// card's share from team leaves that space alone and still restages.
	call(t, alice, "create_project", map[string]any{"name": "other"})
	call(t, alice, "share_project", map[string]any{"project": "other", "group": "alice/crew", "permission": "r"})
	share()
	var direct ShareResult
	if _, err := alice.CallToolStructured(ctx, "share_facts", map[string]any{"fact_ids": []string{a}, "to": "other"}, &direct); err != nil {
		t.Fatal(err)
	}
	var scoped UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001", "from": "team", "restage": true}, &scoped); err != nil || !scoped.Restaged {
		t.Fatalf("unshare from team with restage = %+v, %v; want restaged though other still holds the fact", scoped, err)
	}
	if out := call(t, alice, "unshare_facts", map[string]any{"fact_id": a, "from": "other"}); !strings.Contains(out, "Unshared") {
		t.Fatalf("other lost the fact: unshare from other = %q", out)
	}
}

// Restage also undoes an auto-share.
func TestRestageAnAutoShare(t *testing.T) {
	root := t.TempDir()
	ib, err := staging.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000002", Title: "auto", SourceIDs: []string{"f1"}, Status: staging.StatusAutoShared})
	ib.Close()
	if err := staging.Restage(root, "n-00000002"); err != nil {
		t.Fatal(err)
	}
	ib, _ = staging.Open(root)
	defer ib.Close()
	if it, _ := ib.Get("n-00000002"); it.Status != staging.StatusStaged {
		t.Fatalf("status %q after restaging an auto-share", it.Status)
	}
}

// Undoing a share into a project nobody can read (the nomination's own
// target, say, before it was shared with a group) takes the facts back
// out of it: the store is as it was before the share.
func TestUnshareRestageUndoesFilingIntoAnUnsharedProject(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	ctx := context.Background()
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "notes"})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "first part"}))
	b := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "second part"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "two parts", SourceIDs: []string{a, b}})
	ib.Close()
	var res ShareResult
	if _, err := alice.CallToolStructured(ctx, "share_facts", map[string]any{"nomination_id": "n-00000001", "to": "notes"}, &res); err != nil || len(res.FactIDs) != 2 {
		t.Fatalf("share_facts = %+v, %v", res, err)
	}
	inNotes := func() int {
		memDB, err := db.Open(filepath.Join(aliceRoot, "db"), llm.NewMockLLM(), nil)
		if err != nil {
			t.Fatal(err)
		}
		defer memDB.Close()
		n := 0
		for _, id := range []string{a, b} {
			ms, _ := memDB.Store.MembershipsOf(types.FactID(id))
			for _, m := range ms {
				if m.Project == "notes" {
					n++
				}
			}
		}
		return n
	}
	if n := inNotes(); n != 2 {
		t.Fatalf("after share: %d facts in notes, want 2", n)
	}
	var un UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001", "from": "notes", "restage": true}, &un); err != nil || !un.Restaged || un.Unshared != 2 {
		t.Fatalf("unshare from notes with restage = %+v, %v; want both facts out and restaged", un, err)
	}
	if n := inNotes(); n != 0 {
		t.Fatalf("after undo: %d facts still in notes, want 0", n)
	}
}

// retarget_nomination aims a nomination elsewhere: share_facts with no
// to sends it there, share_status shows the choice, an unknown space is
// refused, and unsharing back to review keeps it.
func TestRetargetNominationOverHTTP(t *testing.T) {
	alice, _, aliceRoot := accountClients(t)
	ctx := context.Background()
	call(t, alice, "set_sharing", map[string]any{"enabled": true})
	call(t, alice, "create_project", map[string]any{"name": "team"})
	call(t, alice, "create_group", map[string]any{"name": "crew"})
	call(t, alice, "share_project", map[string]any{"project": "team", "group": "alice/crew", "permission": "r"})
	a := factIDIn(t, call(t, alice, "add_memory", map[string]any{"content": "a decision"}))
	ib, err := staging.Open(aliceRoot)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(staging.Item{ID: "n-00000001", Title: "one fact", SourceIDs: []string{a}, Target: "notes"})
	ib.Close()

	if _, err := alice.CallTool(ctx, "retarget_nomination", map[string]any{"nomination_id": "n-00000001", "to": "carol/nowhere"}); err == nil || !strings.Contains(err.Error(), "unknown target") {
		t.Fatalf("retarget to an unknown space: err = %v; want it refused", err)
	}
	var res staging.RetargetResult
	if _, err := alice.CallToolStructured(ctx, "retarget_nomination", map[string]any{"nomination_id": "n-00000001", "to": "team"}, &res); err != nil {
		t.Fatal(err)
	}
	if res.From != "notes" || res.To != "team" || res.Override != "team" {
		t.Fatalf("retarget = %+v; want notes → team", res)
	}
	if out := call(t, alice, "share_status", nil); !strings.Contains(out, `"target_override": "team"`) {
		t.Errorf("share_status doesn't show the chosen target: %s", out)
	}
	var shared ShareResult
	if _, err := alice.CallToolStructured(ctx, "share_facts", map[string]any{"nomination_id": "n-00000001"}, &shared); err != nil {
		t.Fatal(err)
	}
	if shared.Target != "team" {
		t.Fatalf("share_facts with no to went to %q; want the chosen target, team", shared.Target)
	}
	var un UnshareResult
	if _, err := alice.CallToolStructured(ctx, "unshare_facts", map[string]any{"fact_id": "n-00000001", "restage": true}, &un); err != nil || !un.Restaged {
		t.Fatalf("unshare restage = %+v, %v", un, err)
	}
	ib, _ = staging.Open(aliceRoot)
	defer ib.Close()
	if it, _ := ib.Get("n-00000001"); it.Status != staging.StatusStaged || it.Aim() != "team" {
		t.Errorf("after unshare: %s aimed at %q; want back in review, still aimed at team", it.Status, it.Aim())
	}
}
