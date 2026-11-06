package sqlitedrv

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"
)

func TestSplitPragmas(t *testing.T) {
	for _, tc := range []struct {
		dsn, base string
		pragmas   []string
	}{
		{"x.db", "x.db", nil},
		{"x.db?_pragma=busy_timeout(5000)", "x.db", []string{"busy_timeout(5000)"}},
		{"file:x.db?mode=ro&_pragma=busy_timeout(5000)", "file:x.db?mode=ro", []string{"busy_timeout(5000)"}},
		{"x.db?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)", "x.db", []string{"journal_mode(WAL)", "busy_timeout(5000)"}},
		{"file:x.db?mode=ro&immutable=1", "file:x.db?mode=ro&immutable=1", nil},
		{"x.db?_pragma=foreign_keys%3Don", "x.db", []string{"foreign_keys=on"}},
	} {
		base, pragmas, err := splitPragmas(tc.dsn)
		if err != nil {
			t.Fatalf("%s: %v", tc.dsn, err)
		}
		if base != tc.base || !reflect.DeepEqual(pragmas, tc.pragmas) {
			t.Errorf("%s: got %q %q, want %q %q", tc.dsn, base, pragmas, tc.base, tc.pragmas)
		}
	}
}

// Pragmas must hold on every pooled connection, not just the first.
func TestPragmasApplyToEveryConnection(t *testing.T) {
	db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "x.db")+"?_pragma=busy_timeout(4321)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(3)
	var conns []*sql.Conn
	for i := 0; i < 3; i++ {
		c, err := db.Conn(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		var ms int
		if err := c.QueryRowContext(t.Context(), "PRAGMA busy_timeout").Scan(&ms); err != nil {
			t.Fatal(err)
		}
		if ms != 4321 {
			t.Errorf("connection %d: busy_timeout = %d, want 4321", i, ms)
		}
	}
	for _, c := range conns {
		c.Close()
	}
}

func TestFTS5Available(t *testing.T) {
	db, err := sql.Open(DriverName, ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE VIRTUAL TABLE t USING fts5(content)`); err != nil {
		t.Fatalf("fts5: %v", err)
	}
}

func TestBadPragmaFailsOpen(t *testing.T) {
	db, err := sql.Open(DriverName, filepath.Join(t.TempDir(), "x.db")+"?_pragma=busy_timeout(")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Ping(); err == nil {
		t.Fatal("a malformed pragma opened without error")
	}
}

// mattn would set synchronous=NORMAL; stores that don't ask for it keep
// SQLite's FULL, and a store that asks for NORMAL gets it.
func TestSynchronousDefaultsToFull(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		query string
		want  int
	}{
		{"", 2},
		{"?_pragma=journal_mode(WAL)", 2},
		{"?_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)", 1},
		{"?_sync=OFF", 0},
	} {
		db, err := sql.Open(DriverName, filepath.Join(dir, "x.db")+tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var got int
		if err := db.QueryRow("PRAGMA synchronous").Scan(&got); err != nil {
			t.Fatalf("%q: %v", tc.query, err)
		}
		db.Close()
		if got != tc.want {
			t.Errorf("%q: synchronous = %d, want %d", tc.query, got, tc.want)
		}
	}
}
