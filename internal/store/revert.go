package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// Reverting a store hands it back to the release before the
// single-database layout: `shmem admin migrate --revert` writes the
// imported tables out to the files that release reads, then stamps the
// store with that release's schema version and marks it (MarkReverted).
//
// The mark keeps the build that did the revert from migrating the store
// again the moment a hook or an agent's MCP server opens it: that build
// refuses the store until `shmem admin migrate` is run. Any other build
// that knows the mark is an upgrade made after the revert, so it clears
// the mark and migrates as usual.

// revertSchemaVersion is the schema version of the release a revert
// hands the store back to.
const revertSchemaVersion = 4

var binaryVersion atomic.Value // string

// SetBinaryVersion records the running build's version, which decides
// whether a reverted store is this build's to refuse (see ErrReverted).
// A process that never sets it refuses every reverted store.
func SetBinaryVersion(v string) { binaryVersion.Store(v) }

func runningVersion() string {
	v, _ := binaryVersion.Load().(string)
	return v
}

// ErrReverted is returned for a store this build reverted to the older
// layout and must not migrate again unasked.
var ErrReverted = errors.New("this memory store was reverted to the layout of an older shmem " +
	"(shmem admin migrate --revert): install that release to use it, " +
	"or run 'shmem admin migrate' to bring it back to this one")

const revertedTable = `CREATE TABLE IF NOT EXISTS shmem_reverted (
	by_version  TEXT NOT NULL,
	reverted_at TEXT NOT NULL
)`

// revertedBy returns the version of the build that reverted the store
// behind db, and whether the store is marked reverted at all.
func revertedBy(q interface {
	QueryRow(string, ...any) *sql.Row
}) (string, bool, error) {
	var has int
	if err := q.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'shmem_reverted'`).Scan(&has); err != nil {
		return "", false, err
	}
	if has == 0 {
		return "", false, nil
	}
	var by string
	err := q.QueryRow(`SELECT by_version FROM shmem_reverted LIMIT 1`).Scan(&by)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return by, true, nil
}

// admitReverted decides what an open does with a store whose schema
// version is older than this build's. A store this build reverted is
// refused with ErrReverted. One reverted by another build is an upgrade
// since: the mark is dropped and the open goes on to migrate it.
func admitReverted(db *sql.DB) error {
	by, marked, err := revertedBy(db)
	if err != nil || !marked {
		return err
	}
	if running := runningVersion(); running == "" || by == "" || by == running {
		return ErrReverted
	}
	_, err = db.Exec(`DROP TABLE IF EXISTS shmem_reverted`)
	return err
}

// Reverted reports whether the store in dir carries the mark of a
// revert, whichever build made it.
func Reverted(dir string) (bool, error) {
	path := filepath.Join(dir, "shmem.db")
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return false, nil
	}
	db, err := openPlain(path)
	if err != nil {
		return false, err
	}
	defer db.Close()
	_, marked, err := revertedBy(db)
	return marked, err
}

// RefuseReverted returns ErrReverted when the store in dir is one this
// build must leave alone (see admitReverted), for the stores that keep
// files of their own beside it.
func RefuseReverted(dir string) error {
	path := filepath.Join(dir, "shmem.db")
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return nil
	}
	db, err := openPlain(path)
	if err != nil {
		return err
	}
	defer db.Close()
	by, marked, err := revertedBy(db)
	if err != nil || !marked {
		return err
	}
	if running := runningVersion(); running == "" || by == "" || by == running {
		return ErrReverted
	}
	return nil
}

// SchemaVersionOf returns the schema version stamped on the store in
// dir, and false when there is no store there.
func SchemaVersionOf(dir string) (int, bool, error) {
	path := filepath.Join(dir, "shmem.db")
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return 0, false, nil
	}
	db, err := openPlain(path)
	if err != nil {
		return 0, false, err
	}
	defer db.Close()
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		return 0, false, err
	}
	return v, true, nil
}

// MarkReverted stamps the store in dir with the schema version of the
// release before the single-database layout and marks it reverted by
// this build. Both commit together. The caller has already written the
// imported tables back out to that release's files.
func MarkReverted(dir string) error {
	path := filepath.Join(dir, "shmem.db")
	db, err := openPlain(path)
	if err != nil {
		return err
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("mark reverted: %w", err)
	}
	err = func() error {
		var onDisk int
		if err := c.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&onDisk); err != nil {
			return err
		}
		if onDisk > CurrentSchemaVersion {
			return newerSchemaErr(dir, onDisk)
		}
		for _, stmt := range []string{
			revertedTable,
			`DELETE FROM shmem_reverted`,
		} {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return err
			}
		}
		if _, err := c.ExecContext(ctx, `INSERT INTO shmem_reverted (by_version, reverted_at) VALUES (?, ?)`,
			runningVersion(), time.Now().UTC().Format(time.RFC3339)); err != nil {
			return err
		}
		// Empty once every import has been written back out; an older
		// release has no use for it.
		var left int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'legacy_imports'`).Scan(&left); err != nil {
			return err
		}
		if left > 0 {
			var rows int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM legacy_imports`).Scan(&rows); err != nil {
				return err
			}
			if rows == 0 {
				if _, err := c.ExecContext(ctx, `DROP TABLE legacy_imports`); err != nil {
					return err
				}
			}
		}
		_, err := c.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, revertSchemaVersion))
		return err
	}()
	if err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return fmt.Errorf("mark reverted: %w", err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return fmt.Errorf("mark reverted: %w", err)
	}
	return nil
}

// ClearReverted removes the mark MarkReverted left on the store in dir,
// so the next open migrates it again. It is what running
// `shmem admin migrate` on a reverted store does first.
func ClearReverted(dir string) error {
	path := filepath.Join(dir, "shmem.db")
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return nil
	}
	db, err := openPlain(path)
	if err != nil {
		return err
	}
	defer db.Close()
	_, marked, err := revertedBy(db)
	if err != nil || !marked {
		return err
	}
	_, err = db.Exec(`DROP TABLE IF EXISTS shmem_reverted`)
	return err
}

// openPlain opens a store file as it is: no schema work, no version
// stamp.
func openPlain(path string) (*sql.DB, error) {
	return sql.Open(sqlitedrv.DriverName, path+"?"+busyTimeoutPragma)
}
