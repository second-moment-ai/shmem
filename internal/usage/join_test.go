package usage

import (
	"strings"
	"testing"
	"time"
)

func readByID(t *testing.T, d *DB, id string) (toolUse, session, source string) {
	t.Helper()
	if err := d.db.QueryRow(`SELECT tool_use_id, session_id, session_source FROM activity_log WHERE read_id = ?`, id).
		Scan(&toolUse, &session, &source); err != nil {
		t.Fatal(err)
	}
	return
}

type joinFixture struct {
	t    *testing.T
	d    *DB
	dir  string
	base time.Time
}

func newJoinFixture(t *testing.T) *joinFixture {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	setClock(t, base)
	d, dir := openTest(t)
	return &joinFixture{t: t, d: d, dir: dir, base: base}
}

// add records a CLI read of question q (unless surface says otherwise)
// at offset from the hook time.
func (f *joinFixture) add(id, q string, offset time.Duration, r Read) {
	f.t.Helper()
	r.ID, r.Kind = id, KindAsk
	if r.Surface == "" {
		r.Surface = SurfaceCLI
	}
	r.CLIJoinHash = HashCLIJoin(q)
	r.Time = f.base.Add(offset)
	if err := insertRead(f.d, &r, "succeeded"); err != nil {
		f.t.Fatal(err)
	}
}

func (f *joinFixture) join(toolUse, q string) string {
	f.t.Helper()
	id, err := JoinCLIRead(f.d.db, toolUse, "S", "c1", HashCLIJoin(q), f.base)
	if err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *joinFixture) joinedTo(id string) string {
	f.t.Helper()
	tu, _, _ := readByID(f.t, f.d, id)
	return tu
}

// Two Bash calls overlap: B's read starts after A's, but A's hook fires
// last. Each call takes the read of its own question, whatever the order.
func TestJoinCLIRead_OverlappingCalls(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_a", "why does the clamp fail?", -3*time.Minute, Read{SessionID: "S"})
	f.add("r_b", "where is the limiter reset?", -2*time.Minute, Read{SessionID: "S"})
	if got := f.join("toolu_B", "where is the limiter reset?"); got != "r_b" {
		t.Errorf("call B joined %q, want r_b", got)
	}
	if got := f.join("toolu_A", "Why does the  clamp fail?"); got != "r_a" {
		t.Errorf("call A joined %q, want r_a (hash ignores case and spacing)", got)
	}
	if tu, s, src := readByID(t, f.d, "r_a"); tu != "toolu_A" || s != "S" || src != SessionToolUseJoin {
		t.Errorf("r_a = %q %q %q", tu, s, src)
	}
}

// A command that names a shmem read but made none (it failed before
// recording, or was echoed) takes no other call's read.
func TestJoinCLIRead_NoReadOfItsOwn(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_other", "what did we decide about pagination?", -time.Minute, Read{SessionID: "S"})
	if got := f.join("toolu_X", "a question nobody recorded"); got != "" {
		t.Errorf("joined %q, want none", got)
	}
	if tu := f.joinedTo("r_other"); tu != "" {
		t.Errorf("r_other taken by %q", tu)
	}
}

// A read elsewhere (another session, another directory) is never taken
// when it names its session; one that names none may be.
func TestJoinCLIRead_ElsewhereOnlyWithoutSession(t *testing.T) {
	f := newJoinFixture(t)
	q := "what did we decide about pagination?"
	f.add("r_T", q, -2*time.Minute, Read{SessionID: "T", CwdHash: "other"})
	if got := f.join("toolu_X", q); got != "" {
		t.Fatalf("joined %q from session T, want none", got)
	}
	f.add("r_anon", q, -time.Minute, Read{CwdHash: "third"})
	if got := f.join("toolu_X", q); got != "r_anon" {
		t.Errorf("joined %q, want r_anon", got)
	}
	if tu := f.joinedTo("r_T"); tu != "" {
		t.Errorf("r_T taken by %q", tu)
	}
}

// In `shmem ask "$Q"; shmem ask "a"`, the parsed question joins first,
// so the unparsed one's fallback finds its own read alone. Each claimed
// read comes back with its kind and the question its retrievals rows
// recorded ("" for a read that returned nothing).
func TestClaimCLIReads_ParsedFirst(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_Q", "computed", -2*time.Minute, Read{SessionID: "S"})
	f.add("r_a", "a", -time.Minute, Read{SessionID: "S"})
	if _, err := f.d.db.Exec(`INSERT INTO retrievals (fact_id, query_string, event_type, read_id) VALUES ('f1', 'a', 'ask', 'r_a')`); err != nil {
		t.Fatal(err)
	}
	got := ClaimCLIReads(f.dir, "toolu_X", "S", "c1", []string{"", HashCLIJoin("a")}, false)
	want := []ClaimedRead{{ID: "r_a", Kind: KindAsk, Question: "a"}, {ID: "r_Q", Kind: KindAsk}}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Errorf("claimed %+v, want %+v", got, want)
	}
	for _, id := range []string{"r_Q", "r_a"} {
		if tu := f.joinedTo(id); tu != "toolu_X" {
			t.Errorf("%s joined to %q, want toolu_X", id, tu)
		}
	}
}

// A command whose text names no read claims the lone unclaimed read only
// when it started after the session's previous hook run: an older one
// came from a call no hook claimed, or a shell outside the agent.
func TestClaimCLIReads_UnseenOnlyAfterPreviousHook(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_stale", "old", -5*time.Minute, Read{SessionID: "S", SessionSource: SessionEnv})
	if err := InsertHookRun(f.d.db, HookRun{Time: f.base.Add(-2 * time.Minute), Event: "PostToolUse",
		SessionID: "S", ToolUseID: "toolu_prev", Outcome: HookSaved}); err != nil {
		t.Fatal(err)
	}
	if got := ClaimCLIReads(f.dir, "toolu_ls", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: the read predates the previous hook", got)
	}
	f.add("r_new", "new", -time.Minute, Read{SessionID: "S", SessionSource: SessionEnv})
	// Two unclaimed reads, but only one is after the previous hook.
	got := ClaimCLIReads(f.dir, "toolu_script", "S", "c1", []string{""}, true)
	if len(got) != 1 || got[0].ID != "r_new" {
		t.Errorf("claimed %+v, want r_new", got)
	}
	if tu := f.joinedTo("r_stale"); tu != "" {
		t.Errorf("r_stale taken by %q", tu)
	}
}

// The bound is on when a read started, not when it was logged: a long
// or backgrounded read that began before the previous hook and finished
// after it is not taken by a call that names no read. Nor is another
// session's read in the same directory, nor anything when hook runs are
// not recorded, since the bound then has nothing to go by.
func TestClaimCLIReads_UnseenBounds(t *testing.T) {
	f := newJoinFixture(t)
	if err := InsertHookRun(f.d.db, HookRun{Time: f.base.Add(-2 * time.Minute), Event: "PostToolUse",
		SessionID: "S", ToolUseID: "toolu_prev", Outcome: HookSaved}); err != nil {
		t.Fatal(err)
	}
	// Logged a minute ago, started three minutes ago.
	f.add("r_long", "long", -time.Minute, Read{SessionID: "S", SessionSource: SessionEnv, TotalMs: (2 * time.Minute).Milliseconds()})
	if got := ClaimCLIReads(f.dir, "toolu_ls", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: the read started before the previous hook", got)
	}
	if _, err := f.d.db.Exec(`UPDATE activity_log SET tool_use_id = 'toolu_bg' WHERE read_id = 'r_long'`); err != nil {
		t.Fatal(err)
	}

	f.add("r_T", "other session", -30*time.Second, Read{SessionID: "T", SessionSource: SessionEnv, CwdHash: "c1"})
	if got := ClaimCLIReads(f.dir, "toolu_ls2", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: the read is session T's", got)
	}

	f.add("r_S", "own", -10*time.Second, Read{SessionID: "S", SessionSource: SessionEnv})
	t.Setenv("SHMEM_HOOK_RUNS", "off")
	if got := ClaimCLIReads(f.dir, "toolu_ls3", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v with hook runs off, want none", got)
	}
	t.Setenv("SHMEM_HOOK_RUNS", "")
	if got := ClaimCLIReads(f.dir, "toolu_script", "S", "c1", []string{""}, true); len(got) != 1 || got[0].ID != "r_S" {
		t.Errorf("claimed %+v, want r_S", got)
	}
}

// A call that names no read does not take a read whose process knew no
// session, or whose session was guessed from the directory: a `shmem
// ask` the user ran in a terminal in the agent's directory while a long
// call ran. Nor does it take anything when the session has no earlier
// hook run to bound the read's start.
func TestClaimCLIReads_UnseenOnlyFromAgentShell(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_env", "env", -30*time.Second, Read{SessionID: "S", SessionSource: SessionEnv})
	if got := ClaimCLIReads(f.dir, "toolu_first", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: no earlier hook run in the session", got)
	}
	if _, err := f.d.db.Exec(`UPDATE activity_log SET tool_use_id = 'toolu_other' WHERE read_id = 'r_env'`); err != nil {
		t.Fatal(err)
	}
	if err := InsertHookRun(f.d.db, HookRun{Time: f.base.Add(-2 * time.Minute), Event: "UserPromptSubmit",
		SessionID: "S", Outcome: HookSaved}); err != nil {
		t.Fatal(err)
	}
	f.add("r_guess", "guessed", -time.Minute, Read{SessionID: "S", SessionSource: SessionCwdGuess, CwdHash: "c1"})
	if got := ClaimCLIReads(f.dir, "toolu_test", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: the read's session was guessed", got)
	}
	if _, err := f.d.db.Exec(`UPDATE activity_log SET tool_use_id = 'toolu_x' WHERE read_id = 'r_guess'`); err != nil {
		t.Fatal(err)
	}
	f.add("r_none", "no session", -time.Minute, Read{CwdHash: "c1"})
	if got := ClaimCLIReads(f.dir, "toolu_test2", "S", "c1", []string{""}, true); len(got) != 0 {
		t.Errorf("claimed %+v, want none: the read knew no session", got)
	}
}

// Hooks registered at two settings levels both run for one call; the
// one that loses the race to claim a read still reports it, so whichever
// is picked to save the capture labels it.
func TestClaimCLIReads_SiblingClaimedFirst(t *testing.T) {
	f := newJoinFixture(t)
	if err := InsertHookRun(f.d.db, HookRun{Time: f.base.Add(-2 * time.Minute), Event: "UserPromptSubmit",
		SessionID: "S", Outcome: HookSaved}); err != nil {
		t.Fatal(err)
	}
	f.add("r_a", "a", -time.Minute, Read{SessionID: "S", SessionSource: SessionEnv})
	for _, tc := range []struct {
		name   string
		hashes []string
		unseen bool
	}{
		{"parsed", []string{HashCLIJoin("a")}, false},
		{"unseen", []string{""}, true},
	} {
		first := ClaimCLIReads(f.dir, "toolu_"+tc.name, "S", "c1", tc.hashes, tc.unseen)
		second := ClaimCLIReads(f.dir, "toolu_"+tc.name, "S", "c1", tc.hashes, tc.unseen)
		if len(first) != 1 || len(second) != 1 || first[0] != second[0] || first[0].ID != "r_a" {
			t.Errorf("%s: first %+v, second %+v, want r_a both times", tc.name, first, second)
		}
		if _, err := f.d.db.Exec(`UPDATE activity_log SET tool_use_id = '', session_source = 'env' WHERE read_id = 'r_a'`); err != nil {
			t.Fatal(err)
		}
	}
}

// Sibling hooks can split a command's reads: one claims the parsed
// question's read, the other the computed one's. Both return the same
// list, parsed question first, so the label does not depend on which
// sibling saves.
func TestClaimCLIReads_SiblingsSplitSameOrder(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_a", "a", -2*time.Minute, Read{SessionID: "S"})
	f.add("r_b", "computed", -time.Minute, Read{SessionID: "S"})
	hashes := []string{HashCLIJoin("a"), ""}
	// Sibling B's hash join loses r_a to A, then its fallback takes r_b.
	if _, err := f.d.db.Exec(`UPDATE activity_log SET tool_use_id = 'toolu_X' WHERE read_id = 'r_a'`); err != nil {
		t.Fatal(err)
	}
	b := ClaimCLIReads(f.dir, "toolu_X", "S", "c1", hashes, false)
	a := ClaimCLIReads(f.dir, "toolu_X", "S", "c1", hashes, false)
	if len(a) != 2 || len(b) != 2 || a[0] != b[0] || a[1] != b[1] || a[0].ID != "r_a" || a[1].ID != "r_b" {
		t.Errorf("A %+v, B %+v, want [r_a r_b] both", a, b)
	}
}

// Two sessions in one directory ask the same question: each call takes
// its own session's read, not the older one from the other session.
func TestJoinCLIRead_OwnSessionBeforeSameDirectory(t *testing.T) {
	f := newJoinFixture(t)
	q := "what did we decide?"
	f.add("r_T", q, -3*time.Minute, Read{SessionID: "T", CwdHash: "c1"})
	f.add("r_S", q, -time.Minute, Read{SessionID: "S", CwdHash: "c1"})
	if got := f.join("toolu_S", q); got != "r_S" {
		t.Errorf("session S joined %q, want r_S", got)
	}
	var sid string
	if err := f.d.db.QueryRow(`SELECT session_id FROM activity_log WHERE read_id = 'r_T'`).Scan(&sid); err != nil || sid != "T" {
		t.Errorf("r_T session = %q, %v; want T", sid, err)
	}
}

// The same question asked by two calls pairs oldest first; reads outside
// the window, already joined, or not from the CLI are never taken.
func TestJoinCLIRead_RepeatedQuestion(t *testing.T) {
	f := newJoinFixture(t)
	q := "what did we decide about pagination?"
	f.add("r_old", q, -20*time.Minute, Read{SessionID: "S"})
	f.add("r_1", q, -3*time.Minute, Read{SessionID: "S"})
	f.add("r_2", q, -1*time.Minute, Read{SessionID: "S"})
	f.add("r_mcp", q, -2*time.Minute, Read{SessionID: "S", Surface: SurfaceMCP})
	f.add("r_future", q, time.Minute, Read{SessionID: "S"})
	for i, want := range []string{"r_1", "r_2", ""} {
		if got := f.join("toolu_"+string(rune('a'+i)), q); got != want {
			t.Errorf("join %d = %q, want %q", i, got, want)
		}
	}
	if tu := f.joinedTo("r_old"); tu != "" {
		t.Errorf("read outside the window joined to %q", tu)
	}
}

// An unparseable command ("" hash) joins only when exactly one CLI read
// is waiting in its session or directory.
func TestJoinCLIRead_Unparseable(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_elsewhere", "q0", -time.Minute, Read{SessionID: "T"})
	f.add("r_1", "q1", -3*time.Minute, Read{SessionID: "S"})
	if got, _ := JoinCLIRead(f.d.db, "toolu_1", "S", "c1", "", f.base); got != "r_1" {
		t.Errorf("single candidate: joined %q, want r_1", got)
	}
	f.add("r_2", "q2", -2*time.Minute, Read{CwdHash: "c1"})
	f.add("r_3", "q3", -1*time.Minute, Read{SessionID: "S"})
	if got, _ := JoinCLIRead(f.d.db, "toolu_2", "S", "c1", "", f.base); got != "" {
		t.Errorf("two candidates: joined %q, want none", got)
	}
	if f.joinedTo("r_2") != "" || f.joinedTo("r_3") != "" {
		t.Error("an ambiguous unparseable call took a read")
	}
}

// A CLI ask the default remote answered keeps the cli surface (its model
// is remote), so it joins to its Bash call like any other CLI read; an
// MCP read never does.
func TestJoinCLIRead_RemoteAnswered(t *testing.T) {
	f := newJoinFixture(t)
	f.add("r_remote", "what blocks the rollout?", -2*time.Second, Read{Model: ModelRemote})
	f.add("r_mcp", "what blocks the rollout?", -time.Second, Read{Surface: SurfaceMCP, Model: ModelRemote})
	if got := f.join("toolu_1", "what blocks the rollout?"); got != "r_remote" {
		t.Fatalf("joined %q, want r_remote", got)
	}
	if tu := f.joinedTo("r_mcp"); tu != "" {
		t.Errorf("the MCP read was joined to %q", tu)
	}
}

// A read's returned facts are found by the tool call that made it: cited
// facts first, then in the order returned, capped; another call's read
// and a call with no read give nothing.
func TestReturnedByToolUse(t *testing.T) {
	d, dir := openTest(t)
	for _, r := range []Read{
		{ID: "r_a", Surface: SurfaceMCP, ToolUseID: "toolu_a"},
		{ID: "r_b", Surface: SurfaceMCP, ToolUseID: "toolu_b"},
	} {
		if err := insertRead(d, &r, "succeeded"); err != nil {
			t.Fatal(err)
		}
	}
	for _, row := range []struct {
		read, fact string
		rank       any
		cited      int
	}{
		{"r_a", "f1", 1, 0}, {"r_a", "f2", 2, 1}, {"r_a", "f3", 3, 0},
		{"r_a", "f4", nil, 1}, {"r_b", "g1", 1, 0},
	} {
		if _, err := d.db.Exec(`INSERT INTO retrievals(fact_id, event_type, read_id, rank, cited) VALUES (?, 'ask', ?, ?, ?)`,
			row.fact, row.read, row.rank, row.cited); err != nil {
			t.Fatal(err)
		}
	}
	got, err := ReturnedByToolUse(d.db, "toolu_a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if want := "f2 f4 f1 f3"; strings.Join(got, " ") != want {
		t.Errorf("returned = %v, want %s", got, want)
	}
	if got := LoadReturnedByToolUse(dir, "toolu_a", 2); strings.Join(got, " ") != "f2 f4" {
		t.Errorf("capped = %v", got)
	}
	if got := LoadReturnedByToolUse(dir, "toolu_none", 10); len(got) != 0 {
		t.Errorf("no read: %v", got)
	}
	if got := LoadReturnedByToolUse(dir, "", 10); len(got) != 0 {
		t.Errorf("no tool use id: %v", got)
	}
}
