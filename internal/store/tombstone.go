package store

import (
	"database/sql"
	"fmt"
	"os"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// tombstoneVersion is the schema version stamped on the file left where
// an imported database used to be. Every release since the
// schema-version guard refuses a database newer than it understands, so
// an older shmem pointed at the old path says to upgrade instead of
// writing to a file nothing reads any more.
const tombstoneVersion = 1000000

// WriteTombstone replaces the file at oldPath, whose rows now live in the
// database at movedTo, with a small database stamped newer than any
// release understands, recording where the data went.
func WriteTombstone(oldPath, movedTo string) error {
	tmp := oldPath + ".moved.tmp"
	_ = os.Remove(tmp)
	db, err := sql.Open(sqlitedrv.DriverName, tmp)
	if err != nil {
		return err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`CREATE TABLE shmem_moved (moved_to TEXT NOT NULL, moved_at TEXT NOT NULL)`)
	if err == nil {
		_, err = db.Exec(`INSERT INTO shmem_moved (moved_to, moved_at) VALUES (?, ?)`,
			movedTo, time.Now().UTC().Format(time.RFC3339))
	}
	if err == nil {
		_, err = db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, tombstoneVersion))
	}
	db.Close()
	if err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("write tombstone: %w", err)
	}
	_ = os.Chmod(tmp, 0600)
	if err := os.Rename(tmp, oldPath); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// IsTombstone reports whether path is a tombstone (see WriteTombstone).
func IsTombstone(path string) bool {
	if _, err := os.Stat(path); err != nil {
		return false
	}
	db, err := sql.Open(sqlitedrv.DriverName, "file:"+path+"?mode=ro")
	if err != nil {
		return false
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return false
	}
	return v == tombstoneVersion
}
