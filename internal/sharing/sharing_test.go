package sharing

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// newTestPublisher stages an isolated shmem root (no remotes configured
// → pure local flows) with a few facts, returning the publisher and the
// staged fact ids.
func newTestPublisher(t *testing.T) (Publisher, []types.FactID) {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // keep remotes.Load away from the real ~/.shmem
	dbPath := filepath.Join(root, "db")

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	var ids []types.FactID
	for _, content := range []string{
		"Root cause: the burst clamp used Refill instead of Burst",
		"Fix verified: TestBurst green after clamping to Burst",
	} {
		id, ierr := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: time.Now(), CallerUser: "dan",
		})
		if ierr != nil {
			t.Fatalf("insert: %v", ierr)
		}
		ids = append(ids, id)
	}
	memDB.Save()
	memDB.Close()

	return Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}, ids
}

func membershipProjects(t *testing.T, p Publisher, id types.FactID) []string {
	t.Helper()
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, m := range ms {
		out = append(out, m.Project)
	}
	return out
}

func TestShareAddsMembershipsAndEvent(t *testing.T) {
	p, ids := newTestPublisher(t)

	res, err := p.Share([]string{string(ids[0]), string(ids[1])}, "team-memories")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if len(res.LedgerEntries) != 2 {
		t.Errorf("want 2 ledger entries, got %d", len(res.LedgerEntries))
	}
	// The share is a membership, not a copy: same fact id, new project.
	for _, id := range ids {
		got := membershipProjects(t, p, id)
		if len(got) != 1 || got[0] != "team-memories" {
			t.Errorf("fact %s memberships = %v, want [team-memories]", id, got)
		}
	}
	// An unshared own project has no grants — the share should warn.
	if res.GrantWarning == "" {
		t.Error("expected a no-grants warning for a fresh own project")
	}

	// The event fact landed in the space, snippet-free.
	memDB, _ := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	facts, _ := memDB.Store.FactsSince(time.Unix(0, 0), 100, "team-memories")
	var event *types.Fact
	for i := range facts {
		if facts[i].Metadata["kind"] == "share-event" {
			event = &facts[i]
		}
	}
	if event == nil {
		t.Fatal("no share-event fact in the space")
	}
	if event.Metadata["event"] != "share" || event.Metadata["count"] != "2" {
		t.Errorf("bad event metadata: %+v", event.Metadata)
	}
	if event.Metadata["snippet"] != "" || strings.Contains(event.Content, "burst clamp") {
		t.Error("events must not carry content snippets")
	}

	// Double-share conflicts loudly.
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err == nil ||
		!strings.Contains(err.Error(), "already shared") {
		t.Errorf("double share should conflict, got %v", err)
	}
}

func TestUnshareRemovesMembershipKeepsOwnFact(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err != nil {
		t.Fatal(err)
	}

	res, err := p.Unshare([]string{string(ids[0])}, "team-memories")
	if err != nil {
		t.Fatalf("unshare: %v", err)
	}
	if got := membershipProjects(t, p, ids[0]); len(got) != 0 {
		t.Errorf("membership should be gone, got %v", got)
	}
	// Own-authored bytes survive; the fact is back in default.
	memDB, _ := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if f, _ := memDB.Store.Get(ids[0]); f == nil {
		t.Error("own fact must survive unshare")
	}
	memDB.Close()
	if len(res.LedgerEntries) != 1 || res.LedgerEntries[0].Action != shares.ActionRevoke {
		t.Errorf("want one revoke ledger entry, got %+v", res.LedgerEntries)
	}
	// The private ledger keeps the snippet even though events don't.
	if res.LedgerEntries[0].Refs["snippet"] == "" {
		t.Error("ledger revoke should keep the snippet")
	}

	// Double-unshare conflicts loudly.
	if _, err := p.Unshare([]string{string(ids[0])}, "team-memories"); err == nil ||
		!strings.Contains(err.Error(), "already retracted") {
		t.Errorf("double unshare should conflict, got %v", err)
	}
}

func TestUnshareRefcountsReplicaFact(t *testing.T) {
	p, _ := newTestPublisher(t)

	// A teammate's fact that arrived via a sweep: replica marker
	// stamped at arrival, membership under the full ref.
	memDB, _ := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	foreign, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "taylor's note", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "taylor",
		Metadata: map[string]string{store.ViaKey: store.ViaSweep},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Local membership under an own project (as if dan re-shared it
	// into his own space).
	if _, err := memDB.Store.AddMembership(foreign, "team-memories", "dan", time.Time{}); err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()

	if _, err := p.Unshare([]string{string(foreign)}, "team-memories"); err != nil {
		t.Fatalf("unshare foreign: %v", err)
	}
	memDB, _ = db.Open(p.DBPath, llm.NewMockLLM(), nil)
	defer memDB.Close()
	if f, _ := memDB.Store.Get(foreign); f != nil {
		t.Error("replica should be refcount-deleted on last membership loss")
	}
}

func TestUnshareWarnsOfRemainingSpaces(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Share([]string{string(ids[0])}, "perf-notes"); err != nil {
		t.Fatal(err)
	}

	// Give both projects a grant so they count as audience-bearing.
	grantProject(t, "team-memories")
	grantProject(t, "perf-notes")

	res, err := p.Unshare([]string{string(ids[0])}, "team-memories")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.RemainsIn) != 1 || res.RemainsIn[0] != "perf-notes" {
		t.Errorf("RemainsIn = %v, want [perf-notes]", res.RemainsIn)
	}
}

func TestSharesOfCountsOnlyAudienceBearingSpaces(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err != nil {
		t.Fatal(err)
	}

	// No grants yet: organized, but not shared to any audience.
	ms, err := p.SharesOf(string(ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 0 {
		t.Errorf("ungranted project should not count as shared, got %+v", ms)
	}

	grantProject(t, "team-memories")
	ms, err = p.SharesOf(string(ids[0]))
	if err != nil {
		t.Fatal(err)
	}
	if len(ms) != 1 || ms[0].Project != "team-memories" {
		t.Errorf("SharesOf = %+v, want team-memories", ms)
	}
}

// grantProject writes a read grant on an own project so it counts as
// audience-bearing in these tests.
func grantProject(t *testing.T, name string) {
	t.Helper()
	projectPath, err := projects.GetProjectPath(name)
	if err != nil {
		t.Fatalf("project path: %v", err)
	}
	err = permissions.SaveProjectPermissions(projectPath, &permissions.ProjectPermissions{
		Owner:  "dan",
		Grants: []permissions.Grant{{Group: "dan/demo-team", Perms: permissions.PermRead}},
	})
	if err != nil {
		t.Fatalf("save permissions: %v", err)
	}
}

// writeProjectIgnore stages a per-tag .shmemignore rule file for a
// project, creating the projects/<tag> dir under the test root.
func writeProjectIgnore(t *testing.T, root, tag, body string) string {
	t.Helper()
	dir := filepath.Join(root, "projects", tag)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ".shmemignore")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// A fact shared redacted, then re-shared after its redaction rule is
// removed, must still conflict — otherwise the raw content lands in the
// target alongside its own live redacted stand-in, defeating the
// redaction. The dedup can't rely on this second share also redacting.
func TestReshareAfterRuleRemovedStillConflicts(t *testing.T) {
	p, ids := newTestPublisher(t)

	// A redact rule that fires on the first fact's content, so the share
	// mints a cleaned stand-in (the source id never gains a membership).
	rulePath := writeProjectIgnore(t, p.Root, "team-memories", "burst clamp\n")

	res, err := p.Share([]string{string(ids[0])}, "team-memories")
	if err != nil {
		t.Fatalf("first (redacted) share: %v", err)
	}
	if len(res.RedactionNotes) == 0 {
		t.Fatal("expected the first share to redact; rule did not fire")
	}
	// The source id itself has no membership — only the minted stand-in.
	if got := membershipProjects(t, p, ids[0]); len(got) != 0 {
		t.Fatalf("source fact should have no membership after a redacted share, got %v", got)
	}

	// The rule is edited away before the next share.
	if err := os.Remove(rulePath); err != nil {
		t.Fatal(err)
	}

	// Re-sharing the same source now produces no redaction, so the old
	// redaction-gated guard skipped and checkOwnConflict saw no
	// membership — the raw content used to slip straight through.
	_, err = p.Share([]string{string(ids[0])}, "team-memories")
	if err == nil || !strings.Contains(err.Error(), "already shared") {
		t.Fatalf("re-share after rule removal must conflict on the live redacted stand-in, got %v", err)
	}
}

// The idempotent-retry predicates must recognize the remote's
// end-state conflicts as they actually arrive over the wire (mcpserver
// conflict text wrapped by remotedb.CallTool) and must NOT swallow a
// generic failure. This locks the substring coupling to the #427 server
// text that the partial-failure retry path depends on.
func TestIdempotentConflictPredicates(t *testing.T) {
	// Composed exactly as remotedb.CallTool wraps the mcpserver
	// add_membership / remove_membership conflict errors.
	alreadyShared := errors.New(`remotedb: add_membership returned error: conflict: fact abc is already in project "team-memories" (someone shared it first — pull and re-check)`)
	alreadyGone := errors.New(`remotedb: remove_membership returned error: conflict: fact abc is not in project "team-memories" (already retracted?)`)
	generic := errors.New("remotedb: add_membership returned error: connection refused")

	if !isAlreadyShared(alreadyShared) {
		t.Error("isAlreadyShared must match the add-conflict text")
	}
	if isAlreadyShared(alreadyGone) || isAlreadyShared(generic) || isAlreadyShared(nil) {
		t.Error("isAlreadyShared must not match a remove-conflict, a generic error, or nil")
	}
	if !isAlreadyGone(alreadyGone) {
		t.Error("isAlreadyGone must match the remove-conflict text")
	}
	if isAlreadyGone(alreadyShared) || isAlreadyGone(generic) || isAlreadyGone(nil) {
		t.Error("isAlreadyGone must not match an add-conflict, a generic error, or nil")
	}
}

// Deleting a shared fact retracts it from each audience-bearing space
// first — the unshare event is what tells pulling clients to drop their
// copies — then deletes it. A fact that is only organized into an
// ungranted project has no audience and is deleted without an event.
func TestDeleteRetractsFromSharedSpacesThenDeletes(t *testing.T) {
	p, ids := newTestPublisher(t)
	shared, organized := string(ids[0]), string(ids[1])
	if _, err := p.Share([]string{shared}, "team-memories"); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Share([]string{organized}, "scratch"); err != nil {
		t.Fatal(err)
	}
	grantProject(t, "team-memories")

	// shared is repeated: a duplicate id must not fail its own second retraction.
	res, err := p.Delete([]string{shared, organized, shared, "missing-id"})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Retracted) != 1 || len(res.Retracted["team-memories"]) != 1 || res.Retracted["team-memories"][0] != shared {
		t.Errorf("Retracted = %v, want only the shared fact from team-memories", res.Retracted)
	}
	if len(res.Deleted) != 2 || len(res.NotFound) != 1 || res.NotFound[0] != "missing-id" {
		t.Errorf("Deleted = %v, NotFound = %v", res.Deleted, res.NotFound)
	}

	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	for _, id := range []string{shared, organized} {
		if f, _ := memDB.Store.Get(types.FactID(id)); f != nil {
			t.Errorf("%s survived its delete", id)
		}
	}
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var unshares []types.Fact
	for _, f := range all {
		if f.Metadata["kind"] == "share-event" && f.Metadata["event"] == "unshare" {
			unshares = append(unshares, f)
		}
	}
	if len(unshares) != 1 || unshares[0].Metadata["fact_ids"] != shared || unshares[0].Project != "team-memories" {
		t.Errorf("unshare events = %+v, want one for the shared fact in team-memories", unshares)
	}
}

// A failure part-way through retraction returns the retractions already
// made (they are final — the unshare event is out), so callers can
// report them, and deletes nothing.
func TestDeleteReportsRetractionsBeforeAFailure(t *testing.T) {
	p, ids := newTestPublisher(t)
	id := string(ids[0])
	if _, err := p.Share([]string{id}, "team-memories"); err != nil {
		t.Fatal(err)
	}
	grantProject(t, "team-memories")
	// A foreign space sorts after the own one, and with no remote
	// configured its retraction fails with a non-read-only error.
	p.withLocalDB(func(memDB *db.MemoryDB) {
		if _, err := memDB.Store.AddMembership(types.FactID(id), "zed/space", "zed", time.Time{}); err != nil {
			t.Fatal(err)
		}
	})

	res, err := p.Delete([]string{id})
	if err == nil {
		t.Fatal("want an error from the unreachable foreign space")
	}
	if got := res.Retracted["team-memories"]; len(got) != 1 || got[0] != id {
		t.Errorf("Retracted = %v, want the own-space retraction made before the failure", res.Retracted)
	}
	if len(res.Deleted) != 0 {
		t.Errorf("Deleted = %v, want nothing deleted after a failed retraction", res.Deleted)
	}
	if retracted, _ := res.Notes(); len(retracted) != 1 {
		t.Errorf("Notes() retracted = %v, want one line for callers to report", retracted)
	}
	memDB, oerr := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if oerr != nil {
		t.Fatal(oerr)
	}
	defer memDB.Close()
	if f, _ := memDB.Store.Get(types.FactID(id)); f == nil {
		t.Error("the fact was deleted despite a failed retraction")
	}
}

// Local-only, a delete leaves the pending queue alone: with no remote
// there is nothing to withdraw a push from.
func TestDeleteLocalOnlyLeavesQueueAlone(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Delete([]string{string(ids[0])}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(p.Root, "pending")); !os.IsNotExist(err) {
		t.Errorf("local-only delete touched the pending queue dir (stat err %v)", err)
	}
}

// Local-only, this store is the root another machine may sync from:
// the delete is recorded in its fact stream as a delete event naming
// the deleted ids, and nothing else.
func TestDeleteLocalOnlyRecordsDeleteEvent(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Delete([]string{string(ids[0]), "missing-id"}); err != nil {
		t.Fatal(err)
	}
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var events []types.Fact
	for _, f := range all {
		if sync.IsDeleteEvent(f) {
			events = append(events, f)
		}
	}
	if len(events) != 1 || events[0].Metadata["fact_ids"] != string(ids[0]) || events[0].CallerUser != "dan" {
		t.Fatalf("delete events = %+v, want one naming %s by dan", events, ids[0])
	}
	if strings.Contains(events[0].Content, "burst clamp") {
		t.Errorf("delete event carries content: %q", events[0].Content)
	}
	// The share log is sharing history; a delete of an unshared fact
	// has no place in it.
	if rows, err := p.ShareLog("", time.Time{}, false); err != nil || len(rows) != 0 {
		t.Errorf("share log = %+v, %v; want no rows", rows, err)
	}
}

func TestShareLogSinceAndPerson(t *testing.T) {
	p, ids := newTestPublisher(t)
	if _, err := p.Share([]string{string(ids[0])}, "team-memories"); err != nil {
		t.Fatal(err)
	}
	rows, err := p.ShareLog("", time.Time{}, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 {
		t.Fatalf("want 1 row, got %d", len(rows))
	}
	// Local-only mode: the event's owner falls back to its writer.
	if rows[0].Person != "dan" {
		t.Errorf("person = %q, want dan", rows[0].Person)
	}
	rows, err = p.ShareLog("", time.Now().Add(time.Hour), false)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 0 {
		t.Errorf("since in the future should drop every row, got %d", len(rows))
	}
}

// A target change is private history, and its row says where the
// nomination was aimed before and after.
func TestShareLogRetargetShowsFromAndTo(t *testing.T) {
	p, _ := newTestPublisher(t)
	if _, err := shares.AppendUnder(p.Root, shares.Entry{
		ActorUser: "dan", Action: shares.ActionNominationRetarget, Unit: shares.UnitFact,
		Selector: "n-1", Refs: map[string]string{"title": "a moment", "from": "notes", "to": "bob/team"},
	}); err != nil {
		t.Fatal(err)
	}
	if rows, _ := p.ShareLog("", time.Time{}, false); len(rows) != 0 {
		t.Errorf("public log = %+v; a retarget is private", rows)
	}
	rows, err := p.ShareLog("", time.Time{}, true)
	if err != nil || len(rows) != 1 {
		t.Fatalf("rows = %+v, %v; want one", rows, err)
	}
	if r := rows[0]; r.Event != "retarget" || r.Target != "notes → bob/team" || !r.Private || r.Snippet != "a moment" {
		t.Errorf("row = %+v; want a private retarget notes → bob/team", r)
	}
}

// A fact in no project was captured under the default project's rules
// (projects/default/.shmemignore), so a share applies them too: a rule
// added there after capture still redacts what is shared.
func TestShareAppliesDefaultProjectIgnoreRules(t *testing.T) {
	p, ids := newTestPublisher(t)
	writeProjectIgnore(t, p.Root, "default", "burst clamp\n")

	res, err := p.Share([]string{string(ids[0])}, "team-memories")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	if len(res.RedactionNotes) == 0 {
		t.Fatal("the default project's rule did not fire on a fact in no project")
	}
}

// A share aimed at the default project, from a rule, the default target
// setting or a retarget as well as share_facts, is refused before
// anything is minted: no redacted stand-in is left behind.
func TestShareToDefaultRefusedBeforeMinting(t *testing.T) {
	p, ids := newTestPublisher(t)
	p.Account = "dan@example.com"
	writeProjectIgnore(t, p.Root, "default", "burst clamp\n") // would mint a redacted stand-in
	for _, to := range []string{"default", "dan@example.com/default"} {
		if _, err := p.Share([]string{string(ids[0])}, to); err == nil || !strings.Contains(err.Error(), `cannot share to "default"`) {
			t.Errorf("Share(%q) = %v, want the default-target refusal", to, err)
		}
	}
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	counts, err := memDB.Store.FactCountsByProject()
	if err != nil {
		t.Fatal(err)
	}
	total := 0
	for _, n := range counts {
		total += n
	}
	if total != len(ids) {
		t.Errorf("store holds %d facts after refused shares, want %d (nothing minted)", total, len(ids))
	}
}
