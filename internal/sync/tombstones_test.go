package sync

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func openTestDB(t *testing.T) *db.MemoryDB {
	t.Helper()
	memDB, err := db.Open(filepath.Join(t.TempDir(), "local"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	return memDB
}

func insertWithMembership(t *testing.T, memDB *db.MemoryDB, content, author, space, via string) types.FactID {
	t.Helper()
	var meta map[string]string
	if via != "" {
		meta = map[string]string{store.ViaKey: via}
	}
	id, err := memDB.InsertFact(types.Fact{
		ID:         types.NewFactID(),
		Content:    content,
		Source:     types.SourceUser,
		Timestamp:  time.Now(),
		CallerUser: author,
		Metadata:   meta,
	})
	if err != nil {
		t.Fatalf("insert: %v", err)
	}
	if _, err := memDB.Store.AddMembership(id, space, author, time.Time{}); err != nil {
		t.Fatalf("add membership: %v", err)
	}
	return id
}

func unshareEvent(ids []types.FactID, ts time.Time) types.Fact {
	list := ""
	for i, id := range ids {
		if i > 0 {
			list += ","
		}
		list += string(id)
	}
	return types.Fact{
		ID: types.NewFactID(), Content: "unshared", Source: types.SourceTool, Timestamp: ts,
		Metadata: map[string]string{"kind": "share-event", "event": "unshare", "fact_ids": list},
	}
}

func TestApplyShareEventsRemovesMembershipAndRefcounts(t *testing.T) {
	memDB := openTestDB(t)
	const space = "dan/team-memories"

	// A swept replica and a locally-authored fact, both in the space.
	replica := insertWithMembership(t, memDB, "dan's shared note", "dan", space, store.ViaSweep)
	local := insertWithMembership(t, memDB, "taylor's own note", "taylor", space, "")

	event := unshareEvent([]types.FactID{replica, local}, time.Now().Add(time.Minute))
	removed := ApplyShareEvents(memDB, space, []types.Fact{event})
	if removed != 2 {
		t.Fatalf("removed = %d, want 2", removed)
	}

	// The replica lost its last membership — bytes gone.
	if f, _ := memDB.Store.Get(replica); f != nil {
		t.Error("replica should be deleted")
	}
	// The locally-authored fact survives (no replica marker), back in
	// the default project — regardless of any identity strings.
	f, err := memDB.Store.Get(local)
	if err != nil || f == nil {
		t.Fatal("locally-authored fact must survive membership loss")
	}
	ms, _ := memDB.Store.MembershipsOf(local)
	if len(ms) != 0 {
		t.Errorf("local fact should have no memberships left, got %+v", ms)
	}
}

func TestApplyShareEventsOnlyTouchesTheEventsSpace(t *testing.T) {
	memDB := openTestDB(t)

	// A replica whose membership lives in a DIFFERENT space than the
	// one the event arrived from: the event must not reach it — an
	// event's authority is exactly the space it was shared into.
	other := insertWithMembership(t, memDB, "swept elsewhere", "dan", "dan/other-space", store.ViaSweep)

	event := unshareEvent([]types.FactID{other}, time.Now().Add(time.Minute))
	if got := ApplyShareEvents(memDB, "dan/team-memories", []types.Fact{event}); got != 0 {
		t.Fatalf("nothing should be removed, got %d", got)
	}
	if f, _ := memDB.Store.Get(other); f == nil {
		t.Error("a fact outside the event's space must be untouched")
	}
	ms, _ := memDB.Store.MembershipsOf(other)
	if len(ms) != 1 {
		t.Errorf("membership in the other space must survive, got %+v", ms)
	}
}

func TestApplyShareEventsSkipsStaleRetractions(t *testing.T) {
	memDB := openTestDB(t)
	const space = "dan/team-memories"

	// The fact was re-shared AFTER the retraction was written: its
	// current membership postdates the event. A first sweep replays
	// history in one page — the stale unshare must not undo the
	// re-share.
	replica := insertWithMembership(t, memDB, "re-shared fact", "dan", space, store.ViaSweep)
	staleEvent := unshareEvent([]types.FactID{replica}, time.Now().Add(-time.Hour))

	if got := ApplyShareEvents(memDB, space, []types.Fact{staleEvent}); got != 0 {
		t.Fatalf("stale retraction must be skipped, got %d removals", got)
	}
	if f, _ := memDB.Store.Get(replica); f == nil {
		t.Error("re-shared fact must survive a stale retraction")
	}
}

func TestApplyShareEventsIgnoresNonEvents(t *testing.T) {
	memDB := openTestDB(t)
	id := insertWithMembership(t, memDB, "keep me", "dan", "dan/x", store.ViaSweep)

	plain := types.Fact{ID: types.NewFactID(), Content: "just a fact", Timestamp: time.Now()}
	shareEvt := types.Fact{
		ID: types.NewFactID(), Content: "shared 1 fact", Timestamp: time.Now(),
		Metadata: map[string]string{"kind": "share-event", "event": "share", "fact_ids": string(id)},
	}
	if got := ApplyShareEvents(memDB, "dan/x", []types.Fact{plain, shareEvt}); got != 0 {
		t.Fatalf("nothing should be removed, got %d", got)
	}
	if f, _ := memDB.Store.Get(id); f == nil {
		t.Error("fact should be untouched")
	}
}

// A replica an older `pull --project OWNER/NAME` stored with a bare
// NAME membership beside the qualified one: the owner's unshare
// removes only the qualified row, so the bare row pins the copy
// forever. The v3 store upgrade drops that redundant bare row, after
// which the same unshare deletes the replica.
func TestApplyShareEvents_RedundantBareRowRemovedByUpgrade(t *testing.T) {
	const space = "sparks/shmem"
	dir := filepath.Join(t.TempDir(), "local")
	seed := func(memDB *db.MemoryDB) types.FactID {
		t.Helper()
		id, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: "sparks's shared note", Source: types.SourceUser,
			Timestamp: time.Now(), CallerUser: "sparks", OwnerUser: "sparks",
			Metadata: map[string]string{store.ViaKey: store.ViaPull},
		})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{"shmem", space} {
			if _, err := memDB.Store.AddMembership(id, p, "sparks", time.Time{}); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}

	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	pinned := seed(memDB)
	// Without the upgrade the bare row keeps the replica alive.
	ApplyShareEvents(memDB, space, []types.Fact{unshareEvent([]types.FactID{pinned}, time.Now().Add(time.Minute))})
	if f, _ := memDB.Store.Get(pinned); f == nil {
		t.Fatal("setup: expected the bare row to pin the replica before the upgrade")
	}
	id := seed(memDB)
	memDB.Close()

	// Roll the store back to v2 so the next open runs the upgrade.
	raw, err := sql.Open("sqlite", filepath.Join(dir, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{"PRAGMA user_version = 2", "DROP TABLE IF EXISTS schema_migrations"} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	raw.Close()

	memDB, err = db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	if f, _ := memDB.Store.Get(id); f == nil {
		t.Fatal("the upgrade deleted a fact")
	}
	removed := ApplyShareEvents(memDB, space, []types.Fact{unshareEvent([]types.FactID{id}, time.Now().Add(time.Minute))})
	if removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if f, _ := memDB.Store.Get(id); f != nil {
		t.Error("the owner's unshare kept the replica after the upgrade")
	}
	// The earlier-pinned copy lost its qualified row already; its bare
	// row alone is a real placement the upgrade must not touch.
	if f, _ := memDB.Store.Get(pinned); f == nil {
		t.Error("the upgrade removed a bare-only placement")
	}
}

// A store from before the memberships model still carries the legacy
// facts.project column, which the every-open memberships backfill
// reads. The bare row the v3 upgrade deletes must stay gone across
// later opens — a resurrected row would pin the replica again.
func TestApplyShareEvents_LegacyProjectColumnDoesNotResurrectBareRow(t *testing.T) {
	const space = "sparks/shmem"
	dir := filepath.Join(t.TempDir(), "local")
	dbFile := filepath.Join(dir, "facts", "shmem.db")

	memDB, err := db.Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	id, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "sparks's shared note", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "sparks", OwnerUser: "sparks",
		Metadata: map[string]string{store.ViaKey: store.ViaPull},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"shmem", space} {
		if _, err := memDB.Store.AddMembership(id, p, "sparks", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()

	// Give the store the legacy tag column (as a pre-#426 store has,
	// kept for old-binary compatibility) and roll it back to v2.
	raw, err := sql.Open("sqlite", dbFile)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE facts ADD COLUMN project TEXT NOT NULL DEFAULT ''`,
		`UPDATE facts SET project = 'shmem'`,
		`PRAGMA user_version = 2`,
		`DROP TABLE IF EXISTS schema_migrations`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	raw.Close()

	// The upgrade open, then several ordinary ones.
	for i := 0; i < 3; i++ {
		memDB, err = db.Open(dir, llm.NewMockLLM(), nil)
		if err != nil {
			t.Fatalf("open %d: %v", i, err)
		}
		ms, err := memDB.Store.MembershipsOf(id)
		if err != nil {
			t.Fatal(err)
		}
		if len(ms) != 1 || ms[0].Project != space {
			t.Fatalf("open %d: memberships = %+v, want only %s", i, ms, space)
		}
		if i < 2 {
			memDB.Close()
		}
	}
	defer memDB.Close()

	if removed := ApplyShareEvents(memDB, space, []types.Fact{unshareEvent([]types.FactID{id}, time.Now().Add(time.Minute))}); removed != 1 {
		t.Fatalf("removed = %d, want 1", removed)
	}
	if f, _ := memDB.Store.Get(id); f != nil {
		t.Error("the owner's unshare kept the replica")
	}
}
