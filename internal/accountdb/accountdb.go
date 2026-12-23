// Package accountdb opens an account's database for the stores that keep
// their tables beside the facts (the share ledger, staging), brings in
// what an older release kept in a database file of its own, and writes it
// back out for `shmem admin migrate --revert`.
package accountdb

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

const dsnOptions = "?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)"

// Open returns a connection pool on the account database of loc, creating
// the file if the account has none yet. A database written by a newer
// shmem is refused, as the fact store refuses it.
//
// The caller creates its own tables (IF NOT EXISTS) and closes the pool.
// The fact store owns the file's schema version; nothing here stamps it.
func Open(loc storeloc.Location) (*sql.DB, error) {
	if loc.Root == "" && loc.DBPath == "" {
		return nil, fmt.Errorf("open account database: no shmem root")
	}
	return openAt(loc.StoreFile())
}

// openAt is Open for the store file at path.
func openAt(path string) (*sql.DB, error) {
	dir := filepath.Dir(path)
	// A store an older shmem wrote (or none yet) is brought up to date
	// by opening the fact store, which owns the file's schema and its
	// version stamp. Doing it here first keeps the order the same
	// whichever store a process opens first, and refuses a reverted
	// store (see store.ErrReverted) before any table is added to it.
	migrated := false
	for {
		if !exists(path) {
			if migrated {
				return nil, fmt.Errorf("open account database: no store at %s", path)
			}
			if err := migrate(dir); err != nil {
				return nil, err
			}
			migrated = true
			continue
		}
		db, err := sql.Open(sqlitedrv.DriverName, path+dsnOptions)
		if err != nil {
			return nil, fmt.Errorf("open account database: %w", err)
		}
		var onDisk int
		if err := db.QueryRow("PRAGMA user_version").Scan(&onDisk); err != nil {
			db.Close()
			return nil, fmt.Errorf("read account database schema version: %w", err)
		}
		if onDisk > store.CurrentSchemaVersion {
			db.Close()
			return nil, fmt.Errorf(
				"database at %s was created by a newer version of shmem "+
					"(on-disk schema v%d, this binary understands v%d) — "+
					"if shmem was just upgraded, restart this agent session so its shmem "+
					"server runs the new binary; otherwise run: shmem upgrade",
				path, onDisk, store.CurrentSchemaVersion)
		}
		if onDisk == store.CurrentSchemaVersion || migrated {
			// A revert under way has marked the store and not yet
			// lowered its version; its tables are on their way back
			// to files.
			if err := store.RefuseRevertedDB(db); err != nil {
				db.Close()
				return nil, fmt.Errorf("open account database: %w", err)
			}
			return db, nil
		}
		db.Close()
		if err := migrate(dir); err != nil {
			return nil, err
		}
		migrated = true
	}
}

func migrate(dir string) error {
	st, err := store.Open(dir)
	if err != nil {
		return fmt.Errorf("open account database: %w", err)
	}
	return st.Close()
}

// Legacy describes a database file an older release kept beside the
// account database, and how its rows come into the account database.
type Legacy struct {
	// Name records the import; it is never reused for another file.
	Name string
	// Path is the older file.
	Path string
	// MaxVersion is the newest user_version of that file this binary
	// can read.
	MaxVersion int
	// Copy runs inside the import's transaction with the older file
	// attached as "legacy". It must be safe to run again over rows
	// already copied (INSERT OR IGNORE by natural key).
	Copy func(ctx context.Context, c *sql.Conn, legacyVersion int) error
}

// Import copies an older side database into db, once. The rows and the
// record that they were imported commit together, so a crash leaves either
// nothing or the whole import.
//
// Afterwards the older file is moved into <root>/legacy/ and a tombstone
// is left in its place, which an older shmem refuses instead of writing
// to a file nothing reads any more. Export undoes all of it.
func Import(db *sql.DB, loc storeloc.Location, l Legacy) error {
	if err := placeRevertFile(db, l); err != nil {
		return err
	}
	if _, err := os.Stat(l.Path); err != nil {
		return nil
	}
	if done, err := imported(db, l.Name); err != nil || done {
		return err
	}
	// A reverted store's files belong to the older release again.
	if err := store.RefuseReverted(filepath.Dir(loc.StoreFile())); err != nil {
		return err
	}
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()

	if _, err := c.ExecContext(ctx, `ATTACH DATABASE ? AS legacy`, l.Path); err != nil {
		return fmt.Errorf("import %s: attach: %w", l.Name, err)
	}
	detached := false
	detach := func() {
		if !detached {
			_, _ = c.ExecContext(ctx, `DETACH DATABASE legacy`)
			detached = true
		}
	}
	defer detach()

	var legacyVersion int
	if err := c.QueryRowContext(ctx, `PRAGMA legacy.user_version`).Scan(&legacyVersion); err != nil {
		return fmt.Errorf("import %s: read version: %w", l.Name, err)
	}
	if legacyVersion > l.MaxVersion {
		// A tombstone from an import another process finished, or a file
		// from a newer shmem: either way, not ours to read.
		return nil
	}

	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("import %s: %w", l.Name, err)
	}
	// Whether this call did the import. Another process may have done it
	// while this one waited for the write lock; the file at l.Path is
	// then that process's tombstone, and not this call's to set aside.
	copied := false
	err = func() error {
		if _, err := c.ExecContext(ctx, importsTable); err != nil {
			return err
		}
		var n int
		if err := c.QueryRowContext(ctx, `SELECT count(*) FROM main.legacy_imports WHERE name = ?`, l.Name).Scan(&n); err != nil {
			return err
		}
		if n > 0 {
			return nil
		}
		copied = true
		if err := l.Copy(ctx, c, legacyVersion); err != nil {
			return err
		}
		_, err := c.ExecContext(ctx, `INSERT INTO main.legacy_imports (name, imported_at) VALUES (?, ?)`,
			l.Name, time.Now().UTC().Format(time.RFC3339))
		return err
	}()
	if err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return fmt.Errorf("import %s: %w", l.Name, err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return fmt.Errorf("import %s: %w", l.Name, err)
	}
	if !copied {
		return nil
	}

	// Put the older file's write-ahead log into the file before it is
	// set aside, so the archived copy is whole.
	_, _ = c.ExecContext(ctx, `PRAGMA legacy.wal_checkpoint(TRUNCATE)`)
	detach()
	archive(loc, l)
	return nil
}

const importsTable = `CREATE TABLE IF NOT EXISTS main.legacy_imports (
	name        TEXT PRIMARY KEY,
	imported_at TEXT NOT NULL
)`

func imported(db *sql.DB, name string) (bool, error) {
	var n int
	err := db.QueryRow(`SELECT count(*) FROM legacy_imports WHERE name = ?`, name).Scan(&n)
	if err != nil {
		var has int
		if herr := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'legacy_imports'`).Scan(&has); herr == nil && has == 0 {
			return false, nil
		}
		return false, err
	}
	return n > 0, nil
}

// archive moves the imported file into <root>/legacy/ and leaves a
// tombstone at its old path. Best effort: the import is already
// committed, and a file left behind is skipped by the record.
func archive(loc storeloc.Location, l Legacy) {
	dir := filepath.Join(loc.Root, "legacy")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return
	}
	rel, err := filepath.Rel(loc.Root, l.Path)
	if err != nil || rel == "" || rel[0] == '.' {
		rel = filepath.Base(l.Path)
	}
	dest := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return
	}
	if err := os.Rename(l.Path, dest); err != nil {
		return
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(l.Path + suffix)
	}
	_ = store.WriteTombstone(l.Path, loc.StoreFile())
}

// Export describes how a table goes back to the database file an older
// release keeps it in.
type Export struct {
	// Name is the Legacy.Name the file was imported under.
	Name string
	// Path is the older file.
	Path string
	// Version is the user_version that release stamps on the file.
	Version int
	// Schema creates the older file's tables and indexes.
	Schema string
	// Table is the table of db that holds the rows.
	Table string
	// Also lists further tables of db that go back with Table.
	Also []string
	// Copy runs with the new file attached as "legacy" and fills it from
	// main. It only reads main: the tables are dropped afterwards.
	Copy func(ctx context.Context, c *sql.Conn) error
}

// revertFile is where Revert builds the older file before it takes the
// place of the tombstone at path.
func revertFile(path string) string { return path + ".revert.tmp" }

// HasRevertFile reports whether a revert left the file it built for path
// beside it: one that stopped before the file could take its place.
func HasRevertFile(path string) bool {
	_, err := os.Stat(revertFile(path))
	return err == nil
}

// placeRevertFile finishes a revert that stopped after dropping its
// table and before its file took the place of the tombstone: the file is
// then the only copy of the rows, and coming forward again has to bring
// them in. A file left by a revert that stopped earlier holds rows the
// table still has, so bringing it in changes nothing.
func placeRevertFile(db *sql.DB, l Legacy) error {
	tmp := revertFile(l.Path)
	if _, err := os.Stat(tmp); err != nil {
		return nil
	}
	if done, err := imported(db, l.Name); err != nil || done {
		// Still recorded as imported: that revert never committed, and
		// the table has every row.
		return err
	}
	if _, err := os.Stat(l.Path); err == nil && !store.IsTombstone(l.Path) {
		return nil // a file an older release owns; the leftover is not it
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		_ = os.Remove(l.Path + suffix)
	}
	if err := os.Rename(tmp, l.Path); err != nil {
		return fmt.Errorf("import %s: a revert left its rows in %s, which could not be moved to %s: %w", l.Name, tmp, l.Path, err)
	}
	return nil
}

// Revert writes a table of db back to the file an older release reads,
// then drops the table and forgets the import. It reports whether there
// was a table to write. The file is built beside its final path and
// renamed over the tombstone once the drop has committed; a revert that
// stops anywhere can be run again.
func Revert(db *sql.DB, e Export) (bool, error) {
	tmp := revertFile(e.Path)
	place := func() error {
		for _, suffix := range []string{"-wal", "-shm"} {
			_ = os.Remove(e.Path + suffix)
		}
		if err := os.Rename(tmp, e.Path); err != nil {
			return fmt.Errorf("revert %s: the rows are in %s, which could not take the place of %s: %w", e.Name, tmp, e.Path, err)
		}
		return nil
	}
	var has int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = ?`, e.Table).Scan(&has); err != nil {
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	if has == 0 {
		// A revert that stopped after dropping the table left the rows
		// in the finished file beside its final path.
		if _, err := os.Stat(tmp); err == nil {
			return true, place()
		}
		return false, nil
	}
	// A file an older release still owns (present, not a tombstone, never
	// imported) is the data; the table can only be an empty one a later
	// open created. Writing the table out would replace the file.
	if _, err := os.Stat(e.Path); err == nil && !store.IsTombstone(e.Path) {
		if done, err := imported(db, e.Name); err != nil {
			return false, fmt.Errorf("revert %s: %w", e.Name, err)
		} else if !done {
			var rows int
			if err := db.QueryRow(`SELECT count(*) FROM ` + e.Table).Scan(&rows); err != nil {
				return false, fmt.Errorf("revert %s: %w", e.Name, err)
			}
			if rows > 0 {
				return false, fmt.Errorf("revert %s: %s was never imported, and the database has %d rows of its own; run 'shmem admin migrate' first", e.Name, e.Path, rows)
			}
			if _, err := db.Exec(`DROP TABLE ` + e.Table); err != nil {
				return false, fmt.Errorf("revert %s: %w", e.Name, err)
			}
			return false, nil
		}
	}
	if err := os.MkdirAll(filepath.Dir(e.Path), 0700); err != nil {
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	_ = os.Remove(tmp)
	committed := false
	defer func() {
		if !committed {
			_ = os.Remove(tmp)
		}
	}()
	out, err := sql.Open(sqlitedrv.DriverName, tmp)
	if err != nil {
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	out.SetMaxOpenConns(1)
	_, err = out.Exec(e.Schema)
	if err == nil {
		_, err = out.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, e.Version))
	}
	out.Close()
	if err != nil {
		return false, fmt.Errorf("revert %s: create file: %w", e.Name, err)
	}
	_ = os.Chmod(tmp, 0600)

	// The write lock on the database is held from before the copy until
	// the tables are dropped, so no row written in between is left out
	// of the file and then dropped. The copy itself runs on a second
	// connection and commits first: SQLite does not commit a database
	// and a file attached to it as one, so the file has to be whole and
	// on disk before the tables go.
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	rollback := func(err error) (bool, error) {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return false, fmt.Errorf("revert %s: %w", e.Name, err)
	}
	if err := fillRevertFile(ctx, db, tmp, e); err != nil {
		return rollback(err)
	}
	for _, table := range append([]string{e.Table}, e.Also...) {
		if _, err := c.ExecContext(ctx, `DROP TABLE IF EXISTS main.`+table); err != nil {
			return rollback(err)
		}
	}
	if _, err := c.ExecContext(ctx, importsTable); err != nil {
		return rollback(err)
	}
	if _, err := c.ExecContext(ctx, `DELETE FROM main.legacy_imports WHERE name = ?`, e.Name); err != nil {
		return rollback(err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		return rollback(err)
	}
	committed = true
	return true, place()
}

// fillRevertFile copies e's rows into the file at tmp and commits it,
// on a connection of its own. The caller holds the database's write
// lock, so what this reads cannot change.
func fillRevertFile(ctx context.Context, db *sql.DB, tmp string, e Export) error {
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `ATTACH DATABASE ? AS legacy`, tmp); err != nil {
		return fmt.Errorf("attach: %w", err)
	}
	defer func() { _, _ = c.ExecContext(ctx, `DETACH DATABASE legacy`) }()
	if _, err := c.ExecContext(ctx, `BEGIN`); err != nil {
		return err
	}
	if err := e.Copy(ctx, c); err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return err
	}
	_, err = c.ExecContext(ctx, `COMMIT`)
	return err
}

// OpenAsIs opens the account database of loc without bringing it up to
// date or refusing a reverted store, for the revert itself. It returns
// nil when the account has no database.
func OpenAsIs(loc storeloc.Location) (*sql.DB, error) {
	path := loc.StoreFile()
	if fi, err := os.Stat(path); err != nil || fi.Size() == 0 {
		return nil, nil
	}
	return sql.Open(sqlitedrv.DriverName, path+dsnOptions)
}
