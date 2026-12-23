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

	n, err := Sweep(memDB, []string{"bob"}, nil, nil)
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
	if n, _ := Sweep(memDB, []string{"bob"}, nil, nil); n != 0 {
		t.Fatalf("second sweep added %d", n)
	}
}

func TestSweep_FlagsConflictWithMySharedFact(t *testing.T) {
	memDB := openTestDB(t)
	mine := put(t, memDB, "bob", "acme", "I promised Initech the old config format keeps working until March", nil)
	put(t, memDB, "bob", "", "private: the old config format parser is ugly", nil) // default project: never named
	// Start the cursor after bob's own facts, as a running machine would be.
	if _, err := Sweep(memDB, []string{"bob"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	theirs := put(t, memDB, "alice", "alice/acme", "We are dropping the old config format in v2, shipping next week", nil)

	var gotMine []types.Fact
	check := func(th types.Fact, m []types.Fact) ([]Conflict, error) {
		gotMine = m
		return []Conflict{{N: 1, Why: "v2 drops the old format next week, but Initech was promised it until March"}}, nil
	}
	var written []types.Fact
	write := func(f types.Fact) error { written = append(written, f); _, err := memDB.InsertFact(f); return err }

	n, err := Sweep(memDB, []string{"bob"}, check, write)
	if err != nil || n != 1 {
		t.Fatalf("Sweep = %d, %v; want 1", n, err)
	}
	if len(gotMine) != 1 || gotMine[0].ID != mine.ID {
		t.Fatalf("checked against %+v; want only bob's shared fact", gotMine)
	}
	if len(written) != 1 {
		t.Fatalf("wrote %d facts", len(written))
	}
	c := written[0]
	if c.Metadata[MetaKind] != KindConflict || c.Metadata[MetaTo] != "alice" || c.Project != "acme" {
		t.Fatalf("conflict fact = %+v", c)
	}
	if want := string(theirs.ID) + "," + string(mine.ID); c.Metadata[MetaRe] != want {
		t.Fatalf("re = %q, want %q", c.Metadata[MetaRe], want)
	}
	items := take()
	if len(items) != 1 || items[0].Kind != push.KindConflict || items[0].FactID != string(c.ID) {
		t.Fatalf("queue = %+v", items)
	}
}

func TestSweep_NoDuplicateConflict(t *testing.T) {
	memDB := openTestDB(t)
	mine := put(t, memDB, "bob", "acme", "old config format supported until March", nil)
	theirs := put(t, memDB, "alice", "alice/acme", "dropping old config format now", nil)
	put(t, memDB, "alice", "alice/acme", "already flagged", map[string]string{
		MetaKind: KindConflict, MetaTo: "bob", MetaRe: string(theirs.ID) + "," + string(mine.ID)})
	write := func(f types.Fact) error { t.Fatalf("wrote a duplicate conflict"); return nil }
	check := func(types.Fact, []types.Fact) ([]Conflict, error) { return []Conflict{{N: 1, Why: "x"}}, nil }
	if _, err := Sweep(memDB, []string{"bob"}, check, write); err != nil {
		t.Fatal(err)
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

func TestParseConflicts(t *testing.T) {
	got, err := parseConflicts("Sure:\n```json\n{\"conflicts\":[{\"n\":2,\"why\":\"a vs b\"}]}\n```")
	if err != nil || len(got) != 1 || got[0].N != 2 {
		t.Fatalf("parseConflicts = %+v, %v", got, err)
	}
	if got, err := parseConflicts(`{"conflicts":[]}`); err != nil || len(got) != 0 {
		t.Fatalf("empty = %+v, %v", got, err)
	}
}

func TestSweep_FollowUpAndResolvedKinds(t *testing.T) {
	memDB := openTestDB(t)
	root := put(t, memDB, "bob", "acme", "Review the migration?", map[string]string{MetaKind: KindNudge, MetaTo: "alice"})
	if _, err := Sweep(memDB, []string{"bob"}, nil, nil); err != nil {
		t.Fatal(err)
	}
	put(t, memDB, "alice", "alice/acme", "On it", map[string]string{MetaKind: KindNudge, MetaTo: "bob", MetaRe: string(root.ID)})
	put(t, memDB, "alice", "alice/acme", "Done", map[string]string{MetaKind: KindNudge, MetaTo: "bob", MetaRe: string(root.ID), MetaStatus: StatusResolved})
	if _, err := Sweep(memDB, []string{"bob"}, nil, nil); err != nil {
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
