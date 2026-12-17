package shares

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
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

// The ledger is a table of the account database: it refuses a database
// stamped by a newer shmem, as the fact store does, and reopening it
// writes nothing.
func TestLedgerSchemaVersionGuard(t *testing.T) {
	root := t.TempDir()
	l, err := Open(root)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	l.Close()
	dbFile := filepath.Join(root, "db", "facts", "shmem.db")
	if _, err := os.Stat(dbFile); err != nil {
		t.Fatalf("the ledger should be in the account database: %v", err)
	}
	if _, err := os.Stat(Path(root)); err == nil {
		t.Error("a new ledger should not create shares.db")
	}

	obs, err := sql.Open("sqlite", dbFile)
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
		t.Fatalf("reopen: %v", err)
	}
	l2.Close()
	if after := dataVersion(); after != before {
		t.Errorf("reopening the ledger wrote to the database: data_version %d → %d", before, after)
	}

	setUserVersion(t, dbFile, store.CurrentSchemaVersion+1)
	if _, err := Open(root); err == nil {
		t.Fatal("expected Open to refuse a database stamped by a newer shmem")
	} else if !strings.Contains(err.Error(), "newer version of shmem") {
		t.Fatalf("wrong refusal error: %v", err)
	}
}

// legacyLedger writes a shares.db as releases before the account database
// did, with one entry.
func legacyLedger(t *testing.T, root, id string) {
	t.Helper()
	db, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO share_log (id, ts, action, unit, selector, target) VALUES (?, '2026-01-02T03:04:05Z', 'publish', 'fact', 'f1', 'team')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 1`); err != nil {
		t.Fatal(err)
	}
}

func ledgerIDs(t *testing.T, root string) []string {
	t.Helper()
	l, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	rows, err := l.db.Query(`SELECT id FROM share_log ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// Entries an older release wrote to shares.db come into the account
// database on the first open; the file is set aside and a tombstone an
// older shmem refuses is left in its place.
func TestLedgerImportsLegacyFile(t *testing.T) {
	root := t.TempDir()
	legacyLedger(t, root, "old-entry")

	if got := ledgerIDs(t, root); len(got) != 1 || got[0] != "old-entry" {
		t.Fatalf("entries after import = %v, want [old-entry]", got)
	}
	if _, err := os.Stat(filepath.Join(root, "legacy", "shares.db")); err != nil {
		t.Errorf("the imported file should be kept in legacy/: %v", err)
	}
	if got := readUserVersion(t, Path(root)); got <= legacySchemaVersion {
		t.Errorf("shares.db user_version = %d, want a tombstone an older shmem refuses", got)
	}

	// An older shmem that came back and wrote to shares.db is not
	// imported twice, and later opens are quiet.
	l, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(Entry{Action: ActionPublish, Unit: UnitFact, Selector: "f2", Target: "team"}); err != nil {
		t.Fatal(err)
	}
	l.Close()
	if got := ledgerIDs(t, root); len(got) != 2 {
		t.Errorf("entries = %v, want the imported one and the new one", got)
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

// A shares.db that never got its table (an open that stopped before the
// schema) has nothing to import, and is set aside like any other.
func TestLedgerImportsAFileWithoutItsTable(t *testing.T) {
	root := t.TempDir()
	db, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`PRAGMA user_version = 0; CREATE TABLE other (x)`); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if got := ledgerIDs(t, root); len(got) != 0 {
		t.Fatalf("entries = %v, want none", got)
	}
	if got := readUserVersion(t, Path(root)); got <= legacySchemaVersion {
		t.Errorf("shares.db user_version = %d, want a tombstone", got)
	}
}

// A revert that dropped the table and then could not put its file in
// place left the rows only in that file. Coming forward again brings
// them back.
func TestLedgerComesBackFromAStrandedRevertFile(t *testing.T) {
	root := t.TempDir()
	legacyLedger(t, root, "old-entry")
	if got := ledgerIDs(t, root); len(got) != 1 {
		t.Fatalf("entries after import = %v", got)
	}
	loc := storeloc.Location{Root: root}
	if wrote, err := Revert(loc); err != nil || !wrote {
		t.Fatalf("revert = %v, %v", wrote, err)
	}
	// As the revert leaves things when its last rename fails.
	if err := os.Rename(Path(root), Path(root)+".revert.tmp"); err != nil {
		t.Fatal(err)
	}
	if err := store.WriteTombstone(Path(root), filepath.Join(root, "legacy", "shares.db")); err != nil {
		t.Fatal(err)
	}
	if got := ledgerIDs(t, root); len(got) != 1 || got[0] != "old-entry" {
		t.Fatalf("entries after coming forward = %v, want [old-entry]", got)
	}
	if _, err := os.Stat(Path(root) + ".revert.tmp"); err == nil {
		t.Error("the revert's file is still beside shares.db")
	}
}
