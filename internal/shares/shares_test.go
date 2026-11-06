package shares

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

func TestAppendAndList(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	e1, err := l.Append(Entry{
		ActorUser: "dan",
		Action:    ActionPublish,
		Unit:      UnitMemory,
		Selector:  "mem-1",
		Target:    "group:dan/team",
		SourceIDs: []string{"f1", "f2"},
		Refs:      map[string]string{"title": "FTS5 migration decision"},
		Note:      "1 substitution applied",
	})
	if err != nil {
		t.Fatal(err)
	}
	if e1.ID == "" || e1.Timestamp.IsZero() {
		t.Fatal("Append must fill ID and Timestamp")
	}
	if e1.Timestamp.Location() != time.UTC {
		t.Error("timestamps must be normalized to UTC")
	}

	got, err := l.List(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("want 1 entry, got %d", len(got))
	}
	if got[0].Refs["title"] != "FTS5 migration decision" || len(got[0].SourceIDs) != 2 {
		t.Errorf("round-trip lost fields: %+v", got[0])
	}
}

func TestAppendRequiresCore(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	if _, err := l.Append(Entry{Action: ActionPublish, Unit: UnitMemory}); err == nil {
		t.Error("entry without selector must be rejected")
	}
}

func TestListFilters(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	mustAppend := func(e Entry) {
		t.Helper()
		if _, err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	mustAppend(Entry{Timestamp: base, ActorUser: "dan", Action: ActionPublish, Unit: UnitMemory, Selector: "mem-1", Target: "group:dan/team"})
	mustAppend(Entry{Timestamp: base.Add(time.Hour), ActorUser: "dan", Action: ActionProjectShare, Unit: UnitProject, Selector: "customers", Target: "group:dan/team"})
	mustAppend(Entry{Timestamp: base.Add(2 * time.Hour), ActorUser: "dan", Action: ActionNominationDiscard, Unit: UnitNomination, Selector: "rec-9"})

	if got, _ := l.List(Filter{Unit: UnitMemory}); len(got) != 1 || got[0].Selector != "mem-1" {
		t.Errorf("unit filter: %+v", got)
	}
	if got, _ := l.List(Filter{Since: base.Add(90 * time.Minute)}); len(got) != 1 {
		t.Errorf("since filter: %+v", got)
	}
	if got, _ := l.List(Filter{Limit: 2}); len(got) != 2 {
		t.Errorf("limit: %+v", got)
	}
	// Newest first.
	if got, _ := l.List(Filter{}); got[0].Selector != "rec-9" {
		t.Errorf("ordering: %+v", got[0])
	}
}

func TestActiveShares(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	steps := []Entry{
		{Timestamp: base, Action: ActionPublish, Unit: UnitMemory, Selector: "mem-1", Target: "group:g"},
		{Timestamp: base.Add(1 * time.Minute), Action: ActionPublish, Unit: UnitMemory, Selector: "mem-2", Target: "group:g"},
		{Timestamp: base.Add(2 * time.Minute), Action: ActionRevoke, Unit: UnitMemory, Selector: "mem-1", Target: "group:g"},
		{Timestamp: base.Add(3 * time.Minute), Action: ActionProjectShare, Unit: UnitProject, Selector: "customers", Target: "group:g"},
		// Re-publication after revoke: mem-1 shared again, later.
		{Timestamp: base.Add(4 * time.Minute), Action: ActionPublish, Unit: UnitMemory, Selector: "mem-3", Target: "group:h"},
	}
	for _, e := range steps {
		if _, err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}

	active, err := l.ActiveShares()
	if err != nil {
		t.Fatal(err)
	}
	sel := map[string]bool{}
	for _, e := range active {
		sel[e.Selector] = true
	}
	if sel["mem-1"] {
		t.Error("revoked mem-1 must not be active")
	}
	for _, want := range []string{"mem-2", "customers", "mem-3"} {
		if !sel[want] {
			t.Errorf("%s must be active; got %v", want, sel)
		}
	}
}

func TestRepublishAfterRevoke(t *testing.T) {
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	base := time.Date(2026, 8, 1, 12, 0, 0, 0, time.UTC)
	seq := []Entry{
		{Timestamp: base, Action: ActionPublish, Unit: UnitMemory, Selector: "m", Target: "group:g"},
		{Timestamp: base.Add(time.Minute), Action: ActionRevoke, Unit: UnitMemory, Selector: "m", Target: "group:g"},
		{Timestamp: base.Add(2 * time.Minute), Action: ActionPublish, Unit: UnitMemory, Selector: "m", Target: "group:g"},
	}
	for _, e := range seq {
		if _, err := l.Append(e); err != nil {
			t.Fatal(err)
		}
	}
	active, err := l.ActiveShares()
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 1 || active[0].Selector != "m" {
		t.Errorf("re-publication after revoke must be active: %+v", active)
	}
}

func TestUTCNormalizationOrdering(t *testing.T) {
	// Mixed-offset timestamps must still order correctly, because the
	// ledger normalizes to UTC before storage (string order == instant
	// order). This is the failure mode found in the fact-sync cursor.
	l, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	et, _ := time.LoadLocation("America/New_York")
	early := time.Date(2026, 8, 12, 14, 16, 0, 0, et) // 18:16 UTC
	late := time.Date(2026, 8, 12, 18, 55, 0, 0, time.UTC)
	// late is after early in absolute time, but "18:55Z" < "14:16-04:00"
	// would sort wrong lexicographically if offsets were preserved.
	if _, err := l.Append(Entry{Timestamp: late, Action: ActionPublish, Unit: UnitMemory, Selector: "late", Target: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(Entry{Timestamp: early, Action: ActionPublish, Unit: UnitMemory, Selector: "early", Target: "a"}); err != nil {
		t.Fatal(err)
	}
	got, err := l.List(Filter{})
	if err != nil {
		t.Fatal(err)
	}
	if got[0].Selector != "late" {
		t.Errorf("newest-first must be by instant, got %s first", got[0].Selector)
	}
}

// The ledger stamps its schema version on a fresh open and refuses a
// ledger stamped by a newer shmem, mirroring the fact store's guard.
func TestLedgerSchemaVersionGuard(t *testing.T) {
	root := t.TempDir()

	// Fresh open stamps user_version to the current schema.
	l, err := Open(root)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	l.Close()

	if got := readUserVersion(t, Path(root)); got != CurrentSchemaVersion {
		t.Fatalf("fresh ledger user_version = %d, want %d", got, CurrentSchemaVersion)
	}

	// A ledger stamped one ahead is refused, not migrated.
	setUserVersion(t, Path(root), CurrentSchemaVersion+1)
	if _, err := Open(root); err == nil {
		t.Fatal("expected Open to refuse a newer-stamped ledger")
	} else if !strings.Contains(err.Error(), "newer version of shmem") {
		t.Fatalf("wrong refusal error: %v", err)
	}

	// A ledger already at the current version is not re-stamped on reopen
	// (a stamp write bumps data_version). One persistent observer
	// connection sees cross-connection writes via data_version.
	setUserVersion(t, Path(root), CurrentSchemaVersion)
	obs, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	defer obs.Close()
	dataVersion := func() int {
		var v int
		if err := obs.QueryRow("PRAGMA data_version").Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	before := dataVersion()
	l2, err := Open(root)
	if err != nil {
		t.Fatalf("reopen current: %v", err)
	}
	l2.Close()
	if after := dataVersion(); after != before {
		t.Errorf("reopen at current version rewrote the DB: data_version %d → %d", before, after)
	}
}

func readUserVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func setUserVersion(t *testing.T, path string, v int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
		t.Fatal(err)
	}
}
