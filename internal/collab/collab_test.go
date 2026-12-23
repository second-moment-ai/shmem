package collab

import (
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/push"
	"github.com/second-moment-ai/shmem/internal/types"
)

func openTestDB(t *testing.T) *db.MemoryDB {
	t.Helper()
	t.Setenv("SHMEM_ROOT", t.TempDir())
	memDB, err := db.Open(t.TempDir(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { memDB.Close() })
	return memDB
}

func take() []push.Note { return push.TakeUser(projects.GetShmemRoot()) }

func put(t *testing.T, memDB *db.MemoryDB, owner, project, content string, meta map[string]string) types.Fact {
	t.Helper()
	f := types.Fact{
		ID: types.NewFactID(), Content: content, Source: types.SourceUser,
		Timestamp: time.Now(), CallerUser: owner, OwnerUser: owner,
		Project: project, Metadata: meta,
	}
	if _, err := memDB.InsertFact(f); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSweep_DeliversNudgesAddressedToMe(t *testing.T) {
	memDB := openTestDB(t)
	put(t, memDB, "alice", "alice/acme", "Can you review the config migration?",
		map[string]string{MetaKind: KindNudge, MetaTo: "bob"})
	put(t, memDB, "alice", "alice/acme", "Carol, ping me about the launch",
		map[string]string{MetaKind: KindNudge, MetaTo: "carol"})

	n, err := Sweep(memDB, []string{"bob"})
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1 item", n, err)
	}
	items := take()
	if len(items) != 1 || !strings.Contains(items[0].Text, "alice") || items[0].Kind != push.KindNudge {
		t.Fatalf("queue = %+v", items)
	}
	if again := take(); len(again) != 0 {
		t.Fatalf("TakeUser did not empty the queue: %+v", again)
	}
	// The cursor moved past them: a second sweep adds nothing.
	if n, _ := Sweep(memDB, []string{"bob"}); n != 0 {
		t.Fatalf("second sweep added %d", n)
	}
}

func TestThreads_FollowUpsAndResolution(t *testing.T) {
	memDB := openTestDB(t)
	root := put(t, memDB, "alice", "alice/acme", "Review the migration?", map[string]string{MetaKind: KindNudge, MetaTo: "bob"})
	time.Sleep(5 * time.Millisecond)
	reply := put(t, memDB, "bob", "acme", "On it", map[string]string{MetaKind: KindNudge, MetaTo: "alice", MetaRe: string(root.ID)})

	threads, err := Threads(memDB)
	if err != nil || len(threads) != 1 {
		t.Fatalf("Threads = %d, %v", len(threads), err)
	}
	th := threads[0]
	if th.Root.ID != root.ID || len(th.Replies) != 1 || th.Resolved() {
		t.Fatalf("thread = %+v", th)
	}
	if w := th.AwaitingFrom(); len(w) != 1 || w[0] != "alice" {
		t.Fatalf("awaiting %v, want alice", w)
	}
	time.Sleep(5 * time.Millisecond)
	put(t, memDB, "alice", "alice/acme", "Thanks, done", map[string]string{
		MetaKind: KindNudge, MetaTo: "bob", MetaRe: string(reply.ID), MetaStatus: StatusResolved})
	threads, _ = Threads(memDB)
	if len(threads) != 1 || !threads[0].Resolved() || len(threads[0].Replies) != 2 {
		t.Fatalf("after resolve: %+v", threads)
	}
}

func TestSweep_FollowUpAndResolvedKinds(t *testing.T) {
	memDB := openTestDB(t)
	root := put(t, memDB, "bob", "acme", "Review the migration?", map[string]string{MetaKind: KindNudge, MetaTo: "alice"})
	if _, err := Sweep(memDB, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	put(t, memDB, "alice", "alice/acme", "On it", map[string]string{MetaKind: KindNudge, MetaTo: "bob", MetaRe: string(root.ID)})
	put(t, memDB, "alice", "alice/acme", "Done", map[string]string{MetaKind: KindNudge, MetaTo: "bob", MetaRe: string(root.ID), MetaStatus: StatusResolved})
	if _, err := Sweep(memDB, []string{"bob"}); err != nil {
		t.Fatal(err)
	}
	got := take()
	if len(got) != 2 || got[0].Kind != push.KindFollowUp || got[1].Kind != push.KindResolved {
		t.Fatalf("queue = %+v", got)
	}
	if out := push.Format(got); !strings.Contains(out, "shmem nudge reply") {
		t.Fatalf("Format lacks the collab footer: %s", out)
	}
}

func TestEscalate_WritesThreadAndFlags(t *testing.T) {
	memDB := openTestDB(t)
	theirs := put(t, memDB, "alice", "alice/acme", "We remove /v1/export in the Jan 15 release", nil)
	mine := put(t, memDB, "bob", "acme", "I told Globex /v1/export works through February", nil)
	var written types.Fact
	write := func(f types.Fact) error { written = f; _, err := memDB.InsertFact(f); return err }

	n, err := Escalate(theirs, mine, "Alice removes it Jan 15; Bob promised February.", write)
	if err != nil {
		t.Fatal(err)
	}
	if written.Metadata[MetaKind] != KindConflict || written.Metadata[MetaTo] != "alice" || written.Project != "acme" {
		t.Fatalf("conflict fact = %+v", written)
	}
	if n.Kind != push.KindConflict || n.FactID != string(written.ID) {
		t.Fatalf("note = %+v", n)
	}
	if !Flagged(memDB, theirs.ID) || !Flagged(memDB, mine.ID) || !FlaggedIDs(memDB)[string(theirs.ID)] {
		t.Fatal("the thread does not flag both facts")
	}
	// The teammate's sweep delivers it to them as a conflict.
	threads, _ := Threads(memDB)
	if len(threads) != 1 || threads[0].Root.ID != written.ID {
		t.Fatalf("threads = %+v", threads)
	}
}
