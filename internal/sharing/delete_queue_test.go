package sharing_test

import (
	"context"
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// queueUnpushed writes a fact for alice that is still waiting in her
// pending queue, as a capture made while the remote was unreachable.
func (w e2eWorld) queueUnpushed(t *testing.T) types.FactID {
	t.Helper()
	w.alice.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	f := types.Fact{ID: types.NewFactID(), Content: "not pushed yet", Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: "alice"}
	f.DedupKey = sync.ComputeDedupKey(f.Content, f.CallerUser, f.Timestamp)
	if _, err := memDB.InsertFact(f); err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	f.Metadata = map[string]string{"id": string(f.ID), "dedup_key": f.DedupKey}
	q, err := pending.Open(filepath.Join(w.alice.root, "pending"))
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	if _, err := q.Append(f); err != nil {
		t.Fatal(err)
	}
	return f.ID
}

// alicePush drains alice's pending queue to the server.
func (w e2eWorld) alicePush(t *testing.T) pending.DrainResult {
	t.Helper()
	w.alice.use(t)
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	synced, closeSync := sync.OpenHosted(memDB, "")
	defer closeSync()
	res, err := synced.FlushPending(context.Background())
	if err != nil {
		t.Fatalf("push: %v", err)
	}
	return res
}

func (w e2eWorld) serverHas(t *testing.T, id types.FactID) bool {
	t.Helper()
	memDB, err := db.Open(filepath.Join(w.aliceServerRoot, "db"), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	f, err := memDB.Store.Get(id)
	return err == nil && f != nil
}

// Deleting a fact still in the pending queue — alongside one the server
// already holds — succeeds though the server has never seen it, and a
// later push does not resurrect it.
func TestDelete_HostedWithdrawsQueuedFact(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	queued := w.queueUnpushed(t)

	res, err := w.alice.publisher(t).Delete([]string{string(w.fact), string(queued)})
	if err != nil {
		t.Fatalf("delete: %v", err)
	}
	if !slices.Contains(res.Deleted, string(queued)) || !slices.Contains(res.Deleted, string(w.fact)) {
		t.Fatalf("delete result = %+v, want both facts deleted", res)
	}
	if got := w.alicePush(t); got.Sent != 0 {
		t.Errorf("push after delete sent %d fact(s), want 0", got.Sent)
	}
	if w.serverHas(t, queued) || w.serverHas(t, w.fact) {
		t.Error("the server holds a deleted fact after the next push")
	}
}

// A delete the server refuses leaves the queued fact queued: it was not
// deleted, so it must still reach the server.
func TestDelete_HostedServerFailureKeepsFactQueued(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	queued := w.queueUnpushed(t)
	w.failDeletes.Store(true)

	if _, err := w.alice.publisher(t).Delete([]string{string(queued)}); err == nil {
		t.Fatal("a delete the server refused must fail")
	}
	if !w.alice.has(t, queued) {
		t.Fatal("the fact was deleted locally though the server refused")
	}
	if got := w.alicePush(t); got.Sent != 1 || !w.serverHas(t, queued) {
		t.Errorf("push after the failed delete: %+v, want the fact pushed", got)
	}
}

// A pending queue the delete cannot withdraw from (here, one a newer
// shmem wrote) fails the delete before anything is deleted, rather than
// leave a deleted fact queued to push back.
func TestDelete_HostedWithdrawFailureDeletesNothing(t *testing.T) {
	w := newE2EWorld(t, permissions.PermRead)
	queued := w.queueUnpushed(t)
	raw, err := sql.Open("sqlite", filepath.Join(w.alice.root, "pending", "queue.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.Exec(`PRAGMA user_version = 99`); err != nil {
		t.Fatal(err)
	}
	raw.Close()

	res, err := w.alice.publisher(t).Delete([]string{string(queued)})
	if err == nil || len(res.Deleted) != 0 {
		t.Fatalf("delete = %+v, %v; want an error and nothing deleted", res, err)
	}
	if !w.alice.has(t, queued) {
		t.Error("the fact was deleted though its queued push was not withdrawn")
	}
}
