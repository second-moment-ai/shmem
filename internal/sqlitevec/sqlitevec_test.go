package sqlitevec_test

import (
	"database/sql"
	"testing"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/sqlitevec"
)

// sqlite-vec compiles against a vendored copy of the driver's sqlite3.h. If
// a driver upgrade changes SQLite's version, refresh the copy.
func TestHeaderMatchesLinkedSQLite(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var linked, vec string
	if err := db.QueryRow(`SELECT sqlite_version(), vec_version()`).Scan(&linked, &vec); err != nil {
		t.Fatal(err)
	}
	if linked != sqlitevec.HeaderVersion() {
		t.Fatalf("linked SQLite %s, but sqlite-vec compiled against header %s: copy mattn/go-sqlite3's sqlite3-binding.h to internal/sqlitevec/sqlite3.h", linked, sqlitevec.HeaderVersion())
	}
	if vec != "v0.1.6" {
		t.Fatalf("vec_version() = %s", vec)
	}
}
