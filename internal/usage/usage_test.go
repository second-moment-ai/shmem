package usage

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

// Recording is off under go test unless asked for.
func TestMain(m *testing.M) {
	os.Setenv("SHMEM_USAGE", "on")
	os.Exit(m.Run())
}

func setClock(t *testing.T, at time.Time) *time.Time {
	t.Helper()
	cur := at
	old := now
	now = func() time.Time { return cur }
	t.Cleanup(func() { now = old })
	return &cur
}

// storeLogDDL is the two log tables as the store keeps them (with ts_ms),
// which is all Migrate needs; the store's own tests cover the rest.
const storeLogDDL = `
CREATE TABLE activity_log (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
	event_type   TEXT NOT NULL,
	caller_user  TEXT NOT NULL DEFAULT '',
	caller_agent TEXT NOT NULL DEFAULT '',
	status       TEXT NOT NULL DEFAULT '',
	ts_ms        INTEGER
);
CREATE TABLE retrievals (
	id           INTEGER PRIMARY KEY AUTOINCREMENT,
	timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
	fact_id      TEXT NOT NULL,
	query_string TEXT,
	event_type   TEXT NOT NULL,
	caller_user  TEXT NOT NULL DEFAULT '',
	caller_agent TEXT NOT NULL DEFAULT '',
	ts_ms        INTEGER
);`

// newStore writes a store database under dir holding the log tables, with
// the usage schema when migrate is set.
func newStore(t *testing.T, dir string, migrate bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(Path(dir)), 0700); err != nil {
		t.Fatal(err)
	}
	raw, err := sql.Open("sqlite", Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if _, err := raw.Exec(storeLogDDL); err != nil {
		t.Fatal(err)
	}
	if !migrate {
		return
	}
	tx, err := raw.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err := Migrate(tx); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
}

// openTest returns a direct writer on a fresh store with the usage log.
func openTest(t *testing.T) (*DB, string) {
	t.Helper()
	dir := t.TempDir()
	newStore(t, dir, true)
	d, err := OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { d.Close() })
	return d, dir
}

// A direct writer that reaches a store at usage schema 1 first brings it
// to the current version and writes, rather than dropping its row; the
// v1 store's query_hash values carry over to cli_join_hash.
func TestOpenWriter_UpgradesOlderSchema(t *testing.T) {
	dir := t.TempDir()
	newStore(t, dir, true)
	d, err := OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`INSERT INTO activity_log(event_type, status, caller_user, caller_agent, read_id, surface, query_hash)
			VALUES ('ask', 'succeeded', 'u', 'a', 'r1', 'cli', 'abc')`,
		`DROP INDEX idx_activity_cli_join_hash`,
		`UPDATE log_meta SET value = '1' WHERE key = 'usage_schema'`,
	} {
		if _, err := d.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	if _, err := OpenReadOnly(dir); !errors.Is(err, ErrNoSchema) {
		t.Fatalf("read-only open of a v1 store: %v, want ErrNoSchema (readers do not migrate)", err)
	}

	d, err = OpenWriter(dir)
	if err != nil {
		t.Fatalf("OpenWriter on a v1 store: %v", err)
	}
	defer d.Close()
	if !SchemaReady(d.db) {
		t.Fatal("schema not upgraded")
	}
	var h sql.NullString
	if err := d.db.QueryRow(`SELECT cli_join_hash FROM activity_log WHERE read_id = 'r1'`).Scan(&h); err != nil || h.String != "abc" {
		t.Errorf("cli_join_hash = %v, %v; want abc", h, err)
	}
	if err := d.InsertHookRun(HookRun{Agent: "claude-code", Event: "Stop", Outcome: HookSaved}); err != nil {
		t.Errorf("hook run after upgrade: %v", err)
	}
}

// A store at usage schema 3 gains hook_runs.shell_read when a writer
// reaches it: a run written after records its answers, and the reader
// gives "" for a run written before.
func TestOpenWriter_AddsShellRead(t *testing.T) {
	dir := t.TempDir()
	newStore(t, dir, true)
	d, err := OpenWriter(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`ALTER TABLE hook_runs DROP COLUMN shell_read`,
		`INSERT INTO hook_runs(ts_ms, event, outcome) VALUES (1, 'PostToolUse', 'saved')`,
		`UPDATE log_meta SET value = '3' WHERE key = 'usage_schema'`,
	} {
		if _, err := d.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	d.Close()
	r, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatalf("read-only open of a v3 store: %v", err)
	}
	if runs, err := r.RecentHookRuns(5); err != nil || len(runs) != 1 || runs[0].ShellRead != "" {
		t.Errorf("v3 runs = %+v, %v", runs, err)
	}
	r.Close()

	d, err = OpenWriter(dir)
	if err != nil {
		t.Fatalf("OpenWriter on a v3 store: %v", err)
	}
	if err := d.InsertHookRun(HookRun{Event: "PostToolUse", Outcome: HookSaved, ShellRead: ShellReadAnswer(false, true)}); err != nil {
		t.Fatal(err)
	}
	d.Close()
	r, err = OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	runs, err := r.RecentHookRuns(5)
	if err != nil || len(runs) != 2 || runs[0].ShellRead != ShellReadClaimed || runs[1].ShellRead != "" {
		t.Errorf("runs after upgrade = %+v, %v", runs, err)
	}
}

// insertRead writes r as the store does, with status, at r.Time (now
// when unset).
func insertRead(d *DB, r *Read, status string) error {
	if r.Time.IsZero() {
		r.Time = now()
	}
	kind := r.Kind
	if kind == "" {
		kind = KindAsk
	}
	tx, err := d.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := InsertRead(tx, r, LogRow{EventType: kind, Status: status, CallerUser: r.RequesterUser,
		CallerAgent: r.RequesterAgent, Timestamp: r.Time.UTC().Format("2006-01-02 15:04:05"), TsMs: r.Time.UnixMilli()}); err != nil {
		return err
	}
	return tx.Commit()
}

func count(t *testing.T, d *DB, q string) int {
	t.Helper()
	var n int
	if err := d.db.QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestMigrateIdempotent(t *testing.T) {
	d, _ := openTest(t)
	if !SchemaReady(d.db) {
		t.Fatal("schema not ready")
	}
	tx, err := d.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := Migrate(tx); err != nil {
		t.Fatalf("second Migrate: %v", err)
	}
}

// The direct writer never creates a store, and with no usage schema it
// writes nothing.
func TestWriterNeedsStoreAndSchema(t *testing.T) {
	dir := t.TempDir()
	RecordHookRun(dir, HookRun{Outcome: HookSaved, SessionID: "s"})
	if _, err := os.Stat(Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("a usage write created shmem.db")
	}
	newStore(t, dir, false)
	if _, err := OpenWriter(dir); !errors.Is(err, ErrNoSchema) {
		t.Fatalf("OpenWriter on a store without the usage log = %v, want ErrNoSchema", err)
	}
	RecordHookRun(dir, HookRun{Outcome: HookSaved, SessionID: "s"})
	if s, err := LoadSummary(dir, Filter{}); err != nil || s.Saved != 0 {
		t.Errorf("LoadSummary without schema = %+v, %v; want empty", s, err)
	}
}

func TestDisabled(t *testing.T) {
	_, dir := openTest(t)
	t.Setenv("SHMEM_USAGE", "off")
	if _, err := OpenWriter(dir); !errors.Is(err, ErrDisabled) {
		t.Errorf("OpenWriter with SHMEM_USAGE=off = %v", err)
	}
	RecordHookRun(dir, HookRun{Outcome: HookSaved, SessionID: "s"})
	t.Setenv("SHMEM_USAGE", "on")
	if s, _ := LoadSummary(dir, Filter{}); s.Saved != 0 {
		t.Error("a hook run was recorded with SHMEM_USAGE=off")
	}
}

func TestHookRunsOff(t *testing.T) {
	t.Setenv("SHMEM_HOOK_RUNS", "off")
	d, _ := openTest(t)
	if err := InsertHookRun(d.db, HookRun{SessionID: "s1", Outcome: HookSaved}); err != nil {
		t.Fatal(err)
	}
	if n := count(t, d, "SELECT count(*) FROM hook_runs"); n != 0 {
		t.Errorf("hook_runs = %d with SHMEM_HOOK_RUNS=off", n)
	}
	if n := count(t, d, "SELECT count(*) FROM sessions"); n != 1 {
		t.Errorf("sessions = %d, want the session still upserted", n)
	}
}

func TestSessionResolutionOrder(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	clk := setClock(t, base)
	d, _ := openTest(t)
	cwd := HashCwd("/home/user/proj")
	if err := upsertSession(d.db, "hook-session", "claude-code", cwd, base.Add(-10*time.Minute).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	// 1. A client id wins and is marked client.
	r := &Read{Kind: KindAsk, Agent: "claude-code", CwdHash: cwd, SessionID: "client-session"}
	ResolveSession(d.db, r)
	if r.SessionID != "client-session" || r.SessionSource != SessionClient {
		t.Errorf("client: got %q/%q", r.SessionID, r.SessionSource)
	}
	// Env-sourced ids keep their source.
	r = &Read{SessionID: "env-session", SessionSource: SessionEnv}
	ResolveSession(d.db, r)
	if r.SessionSource != SessionEnv {
		t.Errorf("env: got %q", r.SessionSource)
	}
	// 3. No id: the recent session for this agent and cwd.
	r = &Read{Kind: KindAsk, Agent: "claude-code", CwdHash: cwd}
	ResolveSession(d.db, r)
	if r.SessionID != "hook-session" || r.SessionSource != SessionCwdGuess {
		t.Errorf("cwd guess: got %q/%q", r.SessionID, r.SessionSource)
	}
	// A different agent in the same directory is not guessed.
	r = &Read{Kind: KindAsk, Agent: "codex-cli", CwdHash: cwd}
	ResolveSession(d.db, r)
	if r.SessionID != "" || r.SessionSource != SessionNone {
		t.Errorf("other agent: got %q/%q", r.SessionID, r.SessionSource)
	}
	// Too old to guess.
	*clk = base.Add(time.Hour)
	r = &Read{Kind: KindAsk, Agent: "claude-code", CwdHash: cwd}
	ResolveSession(d.db, r)
	if r.SessionSource != SessionNone {
		t.Errorf("stale: got %q/%q", r.SessionID, r.SessionSource)
	}
}

func TestToolUseJoinUpdatesRead(t *testing.T) {
	d, _ := openTest(t)
	// A Claude Code client id from spawn time, stale after /clear.
	r := &Read{ID: "r_join", Kind: KindRecall, Surface: SurfaceMCP, SessionID: "spawn-id", ToolUseID: "toolu_01"}
	if err := insertRead(d, r, "succeeded"); err != nil {
		t.Fatal(err)
	}
	// An insert row with the same (impossible) tool-use id is not a read.
	if _, err := d.db.Exec(`INSERT INTO activity_log(event_type, tool_use_id) VALUES ('insert', 'toolu_01')`); err != nil {
		t.Fatal(err)
	}
	n, err := JoinToolUse(d.db, "toolu_01", "current-id")
	if err != nil || n != 1 {
		t.Fatalf("JoinToolUse = %d, %v", n, err)
	}
	reads, _ := d.RecentReads(1)
	if reads[0].SessionID != "current-id" || reads[0].SessionSource != SessionToolUseJoin {
		t.Errorf("after join: %q/%q", reads[0].SessionID, reads[0].SessionSource)
	}
	if n, _ := JoinToolUse(d.db, "toolu_unknown", "x"); n != 0 {
		t.Errorf("unknown tool use joined %d rows", n)
	}
}

// The writer stores a read's columns, and clears a failed read's abstain
// reason; Outcome reads them back as C2's outcomes.
func TestInsertReadAndOutcome(t *testing.T) {
	d, _ := openTest(t)
	r := &Read{ID: "r_1", Kind: KindAsk, Surface: SurfaceCLI, SessionID: "s", SessionSource: SessionEnv,
		CwdHash: "c", Branch: "main", Project: "p", CrossUser: true, Model: "m", RetrievalMs: Ms(3),
		NRetrieved: 4, NCited: 1, CLIJoinHash: HashCLIJoin("Q"), AbstainReason: AbstainUncited, TotalMs: 9,
		RequesterUser: "u", RequesterAgent: "a"}
	if err := insertRead(d, r, "succeeded"); err != nil {
		t.Fatal(err)
	}
	if err := insertRead(d, &Read{ID: "r_2", AbstainReason: AbstainNoFacts}, "llm_unavailable"); err != nil {
		t.Fatal(err)
	}
	reads, err := d.RecentReads(2)
	if err != nil || len(reads) != 2 {
		t.Fatalf("RecentReads = %v, %v", reads, err)
	}
	got := reads[1]
	if got.ID != "r_1" || got.Kind != KindAsk || got.Surface != SurfaceCLI || got.SessionID != "s" ||
		got.SessionSource != SessionEnv || got.Branch != "main" || got.Project != "p" || !got.CrossUser ||
		got.Model != "m" || *got.RetrievalMs != 3 || got.SynthesisMs != nil || got.NRetrieved != 4 ||
		got.NCited != 1 || got.CLIJoinHash != HashCLIJoin("q") || got.TotalMs != 9 || got.RequesterUser != "u" ||
		got.Status != "succeeded" || got.Outcome() != OutcomeAbstain {
		t.Errorf("read back %+v", got)
	}
	if reads[0].AbstainReason != "" || reads[0].Outcome() != OutcomeError {
		t.Errorf("failed read: abstain %q outcome %q", reads[0].AbstainReason, reads[0].Outcome())
	}
	if n := count(t, d, "SELECT count(*) FROM sessions WHERE session_id = 's'"); n != 1 {
		t.Error("env session not upserted")
	}
	for status, want := range map[string]string{"succeeded": OutcomeOK, "no_facts": OutcomeOK,
		"failed": OutcomeError, "llm_unavailable": OutcomeError, "attempted": OutcomeError} {
		if got := Outcome(status, ""); got != want {
			t.Errorf("Outcome(%q) = %q, want %q", status, got, want)
		}
	}
}

func TestRetrievalRows(t *testing.T) {
	got := RetrievalRows([]string{"a", "b", "c"}, []Cite{
		{N: 1, FactID: "b", Origin: OriginOtherHost}, {N: 2, FactID: "z"}, {N: 3, FactID: "b"},
	})
	want := []RetrievalRow{
		{FactID: "a", Rank: 1}, {FactID: "b", Rank: 2, Cited: true, Origin: OriginOtherHost},
		{FactID: "c", Rank: 3}, {FactID: "z", Cited: true, Origin: OriginSelf},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("RetrievalRows = %+v, want %+v", got, want)
	}
	if rows := RetrievalRows(nil, nil); len(rows) != 0 {
		t.Errorf("empty read: %v", rows)
	}
}

func TestSummary(t *testing.T) {
	base := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	setClock(t, base)
	d, dir := openTest(t)
	add := func(r Read, status string) {
		t.Helper()
		if err := insertRead(d, &r, status); err != nil {
			t.Fatal(err)
		}
	}
	add(Read{Kind: KindAsk, SessionID: "s1", NCited: 2, TotalMs: 100, Project: "p", Cites: []Cite{{N: 1, FactID: "a"}, {N: 2, FactID: "b"}}}, "succeeded")
	add(Read{Kind: KindAsk, SessionID: "s1", AbstainReason: AbstainUncited, TotalMs: 200, Project: "p"}, "succeeded")
	add(Read{Kind: KindAsk, AbstainReason: AbstainNoFacts, TotalMs: 300, Project: "q"}, "no_facts")
	add(Read{Kind: KindRecall, SessionID: "s1", TotalMs: 10, Project: "p"}, "succeeded")
	add(Read{Kind: KindRecall, SessionID: "s2", TotalMs: 5, Time: base.Add(-48 * time.Hour)}, "failed")
	// Rows that are not recorded reads are not counted: an insert, and a
	// read logged without usage columns (an older binary, SHMEM_USAGE=off).
	for _, q := range []string{
		`INSERT INTO activity_log(event_type, status, ts_ms) VALUES ('insert', '', 1)`,
		`INSERT INTO activity_log(event_type, status, ts_ms) VALUES ('ask', 'succeeded', 1)`,
	} {
		if _, err := d.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = InsertHookRun(d.db, HookRun{SessionID: "s1", Outcome: HookSaved, FactID: "f"})
	_ = InsertHookRun(d.db, HookRun{SessionID: "s1", Outcome: HookSkipped, SkipReason: "dedup"})
	_ = InsertHookRun(d.db, HookRun{SessionID: "s1", Outcome: HookFailed, Time: base.Add(-time.Minute)})
	_ = InsertHookRun(d.db, HookRun{SessionID: "s2", Outcome: HookSaved, Time: base.Add(-2 * time.Minute)})

	s, err := d.Summary(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if s.Asks != 3 || s.AsksCited != 1 || s.Recalls != 2 || s.AbstainNoFacts != 1 || s.AbstainUncited != 1 || s.Errors != 1 {
		t.Errorf("read counts: %+v", s)
	}
	if s.Saved != 2 || s.Skipped != 1 || s.Failed != 1 || s.SkipReasons["dedup"] != 1 {
		t.Errorf("hook counts: %+v", s)
	}
	if !s.LastFailureTs.Equal(base.Add(-time.Minute)) {
		t.Errorf("LastFailureTs = %v", s.LastFailureTs)
	}
	// Nearest rank over 5, 10, 100, 200, 300: p95 of five reads is the
	// slowest.
	if s.P50TotalMs != 100 || s.P95TotalMs != 300 {
		t.Errorf("p50/p95 = %d/%d", s.P50TotalMs, s.P95TotalMs)
	}
	if s.SessionCoverage != 0.8 || s.BySessionSource[SessionClient] != 4 || s.BySessionSource[SessionNone] != 1 {
		t.Errorf("coverage %v by source %v", s.SessionCoverage, s.BySessionSource)
	}
	if !s.LastReadTs.Equal(base) {
		t.Errorf("LastReadTs = %v", s.LastReadTs)
	}

	s, _ = d.Summary(Filter{SessionID: "s1"})
	if s.Asks != 2 || s.Recalls != 1 || s.Saved != 1 || s.Failed != 1 {
		t.Errorf("session filter: %+v", s)
	}
	s, _ = d.Summary(Filter{Project: "p", Since: base.Add(-time.Hour)})
	if s.Reads() != 3 {
		t.Errorf("project+since filter: %d reads", s.Reads())
	}

	if n, user, internal := s.UserSkips(); n != 0 || len(user) != 0 || internal["dedup"] != 1 {
		t.Errorf("UserSkips = %d %v %v", n, user, internal)
	}
	if r, ok := s.CiteRate(); !ok || r != 0.5 {
		t.Errorf("CiteRate = %v %v", r, ok)
	}
	if n, w, err := d.Reach(Filter{}); err != nil || n != 2 || w != 2 {
		t.Errorf("Reach = %d %d %v", n, w, err)
	}
	if n, w, _ := d.Reach(Filter{Since: base.Add(-time.Hour)}); n != 2 || w != 1 {
		t.Errorf("Reach since = %d %d", n, w)
	}

	// The read-only path sees the same.
	d.Close()
	s, err = LoadSummary(dir, Filter{SessionID: "s2"})
	if err != nil || s.Errors != 1 || s.Saved != 1 {
		t.Errorf("LoadSummary: %+v, %v", s, err)
	}
	if n, w, err := LoadReach(dir, Filter{}); err != nil || n != 2 || w != 2 {
		t.Errorf("LoadReach = %d %d %v", n, w, err)
	}
	if id, err := LatestSession(dir); err != nil || id != "s1" {
		t.Errorf("LatestSession = %q, %v", id, err)
	}
}

func TestLoadSummaryMissingFile(t *testing.T) {
	dir := t.TempDir()
	s, err := LoadSummary(dir, Filter{})
	if err != nil || s.Reads() != 0 {
		t.Fatalf("got %+v, %v", s, err)
	}
	if id, err := LatestSession(dir); err != nil || id != "" {
		t.Errorf("LatestSession = %q, %v", id, err)
	}
	if got := SkippedToolUses(dir, "s"); got != nil {
		t.Errorf("SkippedToolUses = %v", got)
	}
	if _, err := os.Stat(Path(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("the reader created shmem.db")
	}
}

// The readers never write: a read-only handle cannot, and reading leaves
// the file's bytes as they were.
func TestReadersDoNotWrite(t *testing.T) {
	d, dir := openTest(t)
	_ = insertRead(d, &Read{ID: "r_1", SessionID: "s"}, "succeeded")
	_ = InsertHookRun(d.db, HookRun{SessionID: "s", ToolUseID: "t", Event: "PostToolUse", Outcome: HookSkipped, SkipReason: "short"})
	d.Close()
	before, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	ro, err := OpenReadOnly(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ro.db.Exec(`DELETE FROM hook_runs`); err == nil {
		t.Error("the read-only handle wrote")
	}
	ro.Close()
	_, _ = LoadSummary(dir, Filter{})
	_, _, _ = LoadReach(dir, Filter{})
	_, _ = LatestSession(dir)
	if got := SkippedToolUses(dir, "s"); !got["t"] {
		t.Errorf("SkippedToolUses = %v", got)
	}
	after, err := os.ReadFile(Path(dir))
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Error("reading the usage log changed shmem.db")
	}
}

func TestToolUseIDFromMeta(t *testing.T) {
	cases := []struct {
		meta map[string]any
		want string
	}{
		{map[string]any{"claudecode/toolUseId": "toolu_a"}, "toolu_a"},
		{map[string]any{"tool_use_id": "toolu_b"}, "toolu_b"},
		{map[string]any{"vendor.example/ToolUseID": "toolu_c"}, "toolu_c"},
		{map[string]any{"progressToken": 3}, ""},
	}
	for _, c := range cases {
		if got := ToolUseIDFromMeta(c.meta); got != c.want {
			t.Errorf("%v: got %q want %q", c.meta, got, c.want)
		}
	}
}

func TestDebugMetaKeysNamesOnly(t *testing.T) {
	t.Setenv("SHMEM_USAGE_DEBUG", "1")
	dir := t.TempDir()
	DebugMetaKeys(dir, "ask_memory", map[string]any{"claudecode/toolUseId": "secret-value", "nested": map[string]any{"inner": "v"}})
	b, err := os.ReadFile(filepath.Join(dir, "usage-debug.log"))
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if !strings.Contains(s, "claudecode/toolUseId") || !strings.Contains(s, "nested.inner") || strings.Contains(s, "secret-value") {
		t.Errorf("debug log = %q", s)
	}
}

func TestMiscHelpers(t *testing.T) {
	if id := NewReadID(); len(id) != 10 || !strings.HasPrefix(id, "r_") {
		t.Errorf("NewReadID = %q", id)
	}
	if HashCwd("/a/b") != HashCwd("/a/b/") || len(HashCwd("/a")) != 16 || HashCwd("") != "" {
		t.Error("HashCwd")
	}
	env := map[string]string{"CODEX_THREAD_ID": "c", "CLAUDE_CODE_SESSION_ID": "cc"}
	if got := SessionFromEnv(func(k string) string { return env[k] }); got != "c" {
		t.Errorf("SessionFromEnv = %q", got)
	}
	for name, want := range map[string]bool{
		"mcp__shmem__ask_memory": true, "mcp__plugin_x__recall_memory": true, "recall_memory": true,
		"mcp__shmem__add_memory": false, "Bash": false,
	} {
		if IsReadTool(name) != want {
			t.Errorf("IsReadTool(%q) != %v", name, want)
		}
	}
	type fake struct{ Model string }
	if ModelOf(&fake{Model: "m-1"}) != "m-1" || ModelOf(nil) != "" {
		t.Error("ModelOf")
	}
}

// With two reads, p95 is the slower one, not the faster.
func TestSummaryPercentilesFewReads(t *testing.T) {
	d, _ := openTest(t)
	for _, ms := range []int64{73, 1539} {
		if err := insertRead(d, &Read{Kind: KindAsk, TotalMs: ms}, "succeeded"); err != nil {
			t.Fatal(err)
		}
	}
	s, err := d.Summary(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if s.P50TotalMs != 73 || s.P95TotalMs != 1539 {
		t.Errorf("p50/p95 = %d/%d, want 73/1539", s.P50TotalMs, s.P95TotalMs)
	}
}
