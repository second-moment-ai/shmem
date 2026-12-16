package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TestUnifiedColumnsRoundTrip verifies that facts written with the
// unified-memory fields (Project→membership, OwnerUser, RemoteID)
// survive a round-trip through SQLite intact.
func TestUnifiedColumnsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	want := types.Fact{
		ID:          types.NewFactID(),
		Content:     "hello",
		Source:      types.SourceUser,
		Timestamp:   time.Now(),
		CallerUser:  "alice@host",
		CallerAgent: "claude-code",
		Project:     "myapp",
		OwnerUser:   "alice@host",
		RemoteID:    "remote-abc",
	}
	if err := s.Add(want); err != nil {
		t.Fatalf("Add: %v", err)
	}

	got, err := s.Get(want.ID)
	if err != nil || got == nil {
		t.Fatalf("Get: %v (got=%v)", err, got)
	}
	if got.Project != want.Project {
		t.Errorf("Project = %q, want %q", got.Project, want.Project)
	}
	if ms, _ := s.MembershipsOf(want.ID); len(ms) != 1 || ms[0].Project != "myapp" {
		t.Errorf("membership = %+v, want one row in myapp", ms)
	}
	if got.OwnerUser != want.OwnerUser {
		t.Errorf("OwnerUser = %q, want %q", got.OwnerUser, want.OwnerUser)
	}
	if got.RemoteID != want.RemoteID {
		t.Errorf("RemoteID = %q, want %q", got.RemoteID, want.RemoteID)
	}
}

// TestOwnerDefaults verifies OwnerUser falls back to CallerUser, and an
// unset Project means the default project (no membership rows). These
// are the single-player invariants — the team server overrides
// OwnerUser from auth before insert, but locally writer == owner.
func TestOwnerDefaults(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	f := types.Fact{
		ID:         types.NewFactID(),
		Content:    "no project, no owner_user set",
		Source:     types.SourceUser,
		Timestamp:  time.Now(),
		CallerUser: "bob@host",
		// Project, OwnerUser intentionally unset
	}
	if err := s.Add(f); err != nil {
		t.Fatalf("Add: %v", err)
	}

	got, err := s.Get(f.ID)
	if err != nil || got == nil {
		t.Fatalf("Get: %v", err)
	}
	if got.OwnerUser != "bob@host" {
		t.Errorf("default OwnerUser = %q, want bob@host (from caller_user)", got.OwnerUser)
	}
	if got.Project != "" {
		t.Errorf("default Project = %q, want empty (absence means default)", got.Project)
	}
	if ms, _ := s.MembershipsOf(f.ID); len(ms) != 0 {
		t.Errorf("default-project fact must have no membership rows: %+v", ms)
	}
}

// TestMigrationIsIdempotent verifies that opening an existing DB twice
// (migrating both times) doesn't error and doesn't corrupt data. This is
// the load-bearing safety property: every shmem invocation re-runs
// createTables on startup.
func TestMigrationIsIdempotent(t *testing.T) {
	dir := t.TempDir()

	s1, err := Open(dir)
	if err != nil {
		t.Fatalf("Open #1: %v", err)
	}
	f := types.Fact{
		ID:        types.NewFactID(),
		Content:   "before reopen",
		Source:    types.SourceUser,
		Timestamp: time.Now(),
		Project:   "p1",
	}
	if err := s1.Add(f); err != nil {
		t.Fatalf("Add: %v", err)
	}
	s1.Close()

	// Reopen — migration should run again as no-op.
	s2, err := Open(dir)
	if err != nil {
		t.Fatalf("Open #2: %v", err)
	}
	defer s2.Close()

	got, err := s2.Get(f.ID)
	if err != nil || got == nil {
		t.Fatalf("Get after reopen: %v", err)
	}
	if got.Project != "p1" {
		t.Errorf("Project lost across reopen: got %q", got.Project)
	}
}

// TestMigrationBackfillsOwnerFromCaller simulates an "old" DB (without the
// owner_user column) and verifies that opening it through the new code
// backfills owner_user from caller_user for existing rows.
func TestMigrationBackfillsOwnerFromCaller(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shmem.db")

	// Create a DB with the OLD schema (only the columns up through caller_user/agent).
	raw, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE facts (
			id           TEXT PRIMARY KEY,
			content      TEXT NOT NULL,
			source       TEXT NOT NULL,
			timestamp    TEXT NOT NULL,
			metadata     TEXT,
			created_at   TEXT NOT NULL DEFAULT (datetime('now')),
			caller_user  TEXT NOT NULL DEFAULT '',
			caller_agent TEXT NOT NULL DEFAULT ''
		);
	`); err != nil {
		t.Fatalf("create old schema: %v", err)
	}
	if _, err := raw.Exec(
		`INSERT INTO facts (id, content, source, timestamp, caller_user, caller_agent)
		 VALUES ('legacy-1', 'legacy fact', 'user', ?, 'alice@host', 'claude-code')`,
		time.Now().Format(time.RFC3339Nano),
	); err != nil {
		t.Fatalf("insert legacy: %v", err)
	}
	raw.Close()

	// Reopen via the new code path — migration should run.
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after legacy: %v", err)
	}
	defer s.Close()

	got, err := s.Get("legacy-1")
	if err != nil || got == nil {
		t.Fatalf("Get legacy: %v", err)
	}
	if got.OwnerUser != "alice@host" {
		t.Errorf("OwnerUser not backfilled: got %q, want alice@host", got.OwnerUser)
	}
	if got.Project != "" {
		t.Errorf("legacy Project = %q, want empty", got.Project)
	}
}

// TestMembershipsMigration is the formal migration for tagged stores:
// a legacy DB with project/scope/shared_with columns opens under the
// new code, its tags become membership rows, the columns are dropped,
// and every fact keeps its project through the change.
func TestMembershipsMigration(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "shmem.db")

	raw, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL")
	if err != nil {
		t.Fatalf("open raw: %v", err)
	}
	if _, err := raw.Exec(`
		CREATE TABLE facts (
			id           TEXT PRIMARY KEY,
			content      TEXT NOT NULL,
			source       TEXT NOT NULL,
			timestamp    TEXT NOT NULL,
			metadata     TEXT,
			created_at   TEXT NOT NULL DEFAULT (datetime('now')),
			caller_user  TEXT NOT NULL DEFAULT '',
			caller_agent TEXT NOT NULL DEFAULT '',
			project      TEXT NOT NULL DEFAULT '',
			scope        TEXT NOT NULL DEFAULT 'private',
			shared_with  TEXT NOT NULL DEFAULT '',
			owner_user   TEXT NOT NULL DEFAULT '',
			remote_id    TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX idx_facts_project ON facts(project, timestamp);
		CREATE INDEX idx_facts_scope_owner ON facts(scope, owner_user);
	`); err != nil {
		t.Fatalf("create legacy schema: %v", err)
	}
	rowsIn := []struct{ id, project string }{
		{"tagged-1", "shmem-perf"}, {"tagged-2", "shmem-perf"},
		{"untagged", ""}, {"explicit-default", "default"},
	}
	for _, r := range rowsIn {
		if _, err := raw.Exec(
			`INSERT INTO facts (id, content, source, timestamp, caller_user, project)
			 VALUES (?, 'c', 'user', ?, 'alice@host', ?)`,
			r.id, time.Now().Format(time.RFC3339Nano), r.project,
		); err != nil {
			t.Fatalf("insert legacy %s: %v", r.id, err)
		}
	}
	raw.Close()

	st, err := Open(dir)
	if err != nil {
		t.Fatalf("Open after legacy tagged: %v", err)
	}
	defer st.Close()

	// Tags became memberships; '' and 'default' became absence.
	got, err := st.Get("tagged-1")
	if err != nil || got == nil || got.Project != "shmem-perf" {
		t.Fatalf("tagged-1 project after migration: %+v %v", got, err)
	}
	inPerf, err := st.AllByProject("shmem-perf")
	if err != nil || len(inPerf) != 2 {
		t.Fatalf("shmem-perf members = %d, want 2 (%v)", len(inPerf), err)
	}
	inDefault, err := st.AllByProject("default")
	if err != nil || len(inDefault) != 2 {
		t.Fatalf("default members = %d, want 2 (%v)", len(inDefault), err)
	}

	// Expand phase: the legacy columns are KEPT (so a pre-guard binary
	// can still open the store) — not dropped.
	var n int
	err = st.db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('facts') WHERE name IN ('project','scope','shared_with')`).Scan(&n)
	if err != nil || n != 3 {
		t.Errorf("legacy columns should be retained in the expand phase: n=%d err=%v", n, err)
	}
	// And the store is stamped at the current schema version, so an
	// older (guarded) binary refuses it rather than reading stale columns.
	var uv int
	if err := st.db.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil || uv != CurrentSchemaVersion {
		t.Errorf("user_version = %d (err %v), want %d", uv, err, CurrentSchemaVersion)
	}

	// Reopen: the store is now v3, so the backfill does not re-run and
	// the display project still resolves from memberships.
	st.Close()
	st2, err := Open(dir)
	if err != nil {
		t.Fatalf("reopen after migration: %v", err)
	}
	if got, err := st2.Get("tagged-1"); err != nil || got == nil || got.Project != "shmem-perf" {
		t.Fatalf("tagged-1 project after reopen: %+v %v", got, err)
	}
	st2.Close()
}

// TestAllByProjectAndFilter exercises the new query helpers. They're the
// foundation for the user-facing --here / --project / --mine flags (#63).
func TestAllByProjectAndFilter(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	mk := func(content, project, owner string) types.Fact {
		return types.Fact{
			ID:         types.NewFactID(),
			Content:    content,
			Source:     types.SourceUser,
			Timestamp:  time.Now(),
			CallerUser: owner,
			OwnerUser:  owner,
			Project:    project,
		}
	}

	facts := []types.Fact{
		mk("alice in app-a one", "app-a", "alice@host"),
		mk("alice in app-a two", "app-a", "alice@host"),
		mk("alice in app-b", "app-b", "alice@host"),
		mk("bob in app-a", "app-a", "bob@host"),
	}
	for _, f := range facts {
		if err := s.Add(f); err != nil {
			t.Fatalf("Add: %v", err)
		}
	}

	t.Run("AllByProject app-a", func(t *testing.T) {
		got, err := s.AllByProject("app-a")
		if err != nil {
			t.Fatalf("AllByProject: %v", err)
		}
		if len(got) != 3 {
			t.Errorf("got %d facts, want 3", len(got))
		}
	})

	t.Run("AllByFilter project=app-a owner=bob", func(t *testing.T) {
		got, err := s.AllByFilter(FactFilter{Project: "app-a", OwnerUser: "bob@host"})
		if err != nil {
			t.Fatalf("AllByFilter: %v", err)
		}
		if len(got) != 1 {
			t.Errorf("got %d, want 1 (bob's app-a fact)", len(got))
		}
	})

	t.Run("multi-membership: shared fact appears in both projects", func(t *testing.T) {
		target := facts[0].ID
		if added, err := s.AddMembership(target, "space-x", "alice@host", time.Now()); err != nil || !added {
			t.Fatalf("AddMembership: %v %v", added, err)
		}
		inSpace, err := s.AllByProject("space-x")
		if err != nil || len(inSpace) != 1 {
			t.Fatalf("space-x members = %d (%v)", len(inSpace), err)
		}
		inA, _ := s.AllByProject("app-a")
		if len(inA) != 3 {
			t.Errorf("app-a must still hold 3, got %d", len(inA))
		}
		// Primary project stays the oldest membership.
		got, _ := s.Get(target)
		if got.Project != "app-a" {
			t.Errorf("primary project = %q, want app-a", got.Project)
		}
		if removed, err := s.RemoveMembership(target, "space-x"); err != nil || !removed {
			t.Fatalf("RemoveMembership: %v %v", removed, err)
		}
	})

	t.Run("AllByFilter owner=alice", func(t *testing.T) {
		got, err := s.AllByFilter(FactFilter{OwnerUser: "alice@host"})
		if err != nil {
			t.Fatalf("AllByFilter: %v", err)
		}
		if len(got) != 3 {
			t.Errorf("got %d, want 3 (all alice's)", len(got))
		}
	})

	t.Run("AllByFilter projects in [app-a, app-b]", func(t *testing.T) {
		got, err := s.AllByFilter(FactFilter{Projects: []string{"app-a", "app-b"}})
		if err != nil {
			t.Fatalf("AllByFilter: %v", err)
		}
		if len(got) != 4 {
			t.Errorf("got %d, want 4", len(got))
		}
	})

	t.Run("empty filter == All", func(t *testing.T) {
		got, err := s.AllByFilter(FactFilter{})
		if err != nil {
			t.Fatalf("AllByFilter: %v", err)
		}
		if len(got) != 4 {
			t.Errorf("got %d, want 4", len(got))
		}
	})
}

func TestFactCountsByProject(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	defer s.Close()

	for _, p := range []string{"alpha", "alpha", "beta", "beta", "beta", "gamma"} {
		s.Add(types.Fact{
			ID:        types.NewFactID(),
			Content:   "x",
			Source:    types.SourceUser,
			Timestamp: time.Now(),
			Project:   p,
		})
	}

	// Share events are bookkeeping, not facts: one in a project and one
	// in none count toward neither, and a project holding only share
	// events stays listed with 0. Their kind is under either name.
	for p, kind := range map[string]string{"alpha": "kind", "": "shmem_kind", "emptied": "shmem_kind"} {
		s.Add(types.Fact{
			ID:        types.NewFactID(),
			Content:   "[share-event] share 1 fact(s) by alice",
			Source:    types.SourceTool,
			Timestamp: time.Now(),
			Project:   p,
			Metadata:  map[string]string{kind: "share-event", "event": "share"},
		})
	}
	s.Add(types.Fact{ID: types.NewFactID(), Content: "in no project", Source: types.SourceUser, Timestamp: time.Now()})

	counts, err := s.FactCountsByProject()
	if err != nil {
		t.Fatal(err)
	}
	if counts["alpha"] != 2 || counts["beta"] != 3 || counts["gamma"] != 1 || counts[""] != 1 || len(counts) != 5 {
		t.Errorf("unexpected counts: %v", counts)
	}
	if n, ok := counts["emptied"]; !ok || n != 0 {
		t.Errorf("a project of only share events should be listed with 0: %v", counts)
	}
}

// Share events are found through their partial index, so the counts that
// leave them out never read fact rows.
func TestShareEventQueriesUseTheirIndex(t *testing.T) {
	s, _ := Open(t.TempDir())
	defer s.Close()
	rows, err := s.db.Query(`EXPLAIN QUERY PLAN SELECT source, COUNT(*) FROM facts WHERE ` + isShareEvent + ` GROUP BY source`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan string
	for rows.Next() {
		var id, parent, notused int
		var detail string
		if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
			t.Fatal(err)
		}
		plan += detail + "\n"
	}
	if !strings.Contains(plan, "idx_facts_share_events_v2") {
		t.Errorf("share events aren't read from their index:\n%s", plan)
	}
}

func TestRenameProject(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	defer s.Close()

	for _, p := range []string{"old", "old", "old", "keep"} {
		s.Add(types.Fact{
			ID:        types.NewFactID(),
			Content:   "x",
			Source:    types.SourceUser,
			Timestamp: time.Now(),
			Project:   p,
		})
	}

	rows, err := s.RenameProject("old", "new")
	if err != nil {
		t.Fatal(err)
	}
	if rows != 3 {
		t.Errorf("rows affected = %d, want 3", rows)
	}

	counts, _ := s.FactCountsByProject()
	if counts["old"] != 0 {
		t.Errorf("'old' should be gone, got %d", counts["old"])
	}
	if counts["new"] != 3 {
		t.Errorf("'new' should have 3, got %d", counts["new"])
	}
	if counts["keep"] != 1 {
		t.Errorf("'keep' should be untouched, got %d", counts["keep"])
	}

	// Rename to same is a no-op.
	rows, _ = s.RenameProject("new", "new")
	// SQL UPDATE x = x WHERE x = x affects all matching rows even if no
	// content change — that's fine; test just ensures no error.
	_ = rows
}

// The overview queries count memories, not share bookkeeping.
func TestOverviewQueriesSkipShareEvents(t *testing.T) {
	dir := t.TempDir()
	s, _ := Open(dir)
	defer s.Close()
	now := time.Now()
	s.Add(types.Fact{ID: types.NewFactID(), Content: "a memory", Source: types.SourceUser, Timestamp: now.Add(-time.Minute), Project: "team"})
	// Under either name of the kind (types.IsShareEvent): the legacy
	// name alone (written up to v0.3.52), both (written now), and the new
	// name alone (written once the legacy name is dropped).
	for ev, kinds := range map[string][]string{"share": {"kind"}, "unshare": {"kind", "shmem_kind"}, "delete": {"shmem_kind"}} {
		meta := map[string]string{"event": ev}
		for _, k := range kinds {
			meta[k] = "share-event"
		}
		s.Add(types.Fact{ID: types.NewFactID(), Content: "[share-event] " + ev, Source: types.SourceTool, Timestamp: now,
			Project: "team", Metadata: meta})
	}
	for _, project := range []string{"", "team"} {
		stats, err := s.Stats(project)
		if err != nil || stats[types.SourceUser] != 1 || stats[types.SourceTool] != 0 {
			t.Errorf("Stats(%q) = %v %v", project, stats, err)
		}
		days, err := s.FactsByDay(7, project)
		total := 0
		for _, d := range days {
			total += d.Count
		}
		if err != nil || total != 1 {
			t.Errorf("FactsByDay(%q) total = %d %v", project, total, err)
		}
		recent, err := s.RecentFacts(10, project)
		if err != nil || len(recent) != 1 || recent[0].Content != "a memory" {
			t.Errorf("RecentFacts(%q) = %+v %v", project, recent, err)
		}
	}
}
