package accountdb

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

// State is what older releases kept in small files of their own beside
// the database: an account's settings and lists. What belongs to one
// machine (the push queue, sync cursors, caches of what the server said)
// is not here, and neither are a root's groups: they stay in the files
// they have always been in. Each piece of state is a row of a state
// table, named by the path its file had under the shmem root, holding
// the bytes the file held. A caller reads and writes it whole, as it did
// the file.
//
// A file an older release left is brought in the first time its name is
// read or written, then moved to <root>/legacy/. A file that appears
// again afterwards is ignored. `shmem admin migrate --revert` writes
// every row back to its file (RevertState).

// LocationOf is where the account rooted at root keeps its stores. The
// projects package replaces it with its own, which knows SHMEM_DB_PATH;
// packages below projects call this one.
var LocationOf = func(root string) storeloc.Location { return storeloc.Location{Root: root} }

const stateTable = `CREATE TABLE IF NOT EXISTS state (
	name       TEXT PRIMARY KEY,
	value      BLOB NOT NULL,
	updated_at TEXT NOT NULL
)`

// DBDirPrefix starts the name of state that belongs to the fact store,
// not the account: its file was in the fact database directory, and its
// row is in the database that holds the facts. SHMEM_DB_PATH can put
// both anywhere.
const DBDirPrefix = "@db/"

// StoreMetaState is the fact store's settings and counters, db.json in
// the fact database directory in older releases.
const StoreMetaState = DBDirPrefix + "db.json"

// stateFile is where an older release kept the state called name.
func stateFile(loc storeloc.Location, name string) string {
	if rest, ok := strings.CutPrefix(name, DBDirPrefix); ok {
		return filepath.Join(loc.FactDBPath(), filepath.FromSlash(rest))
	}
	return filepath.Join(loc.Root, filepath.FromSlash(name))
}

// stateDBFile is the database that holds the state called name.
func stateDBFile(loc storeloc.Location, name string) string {
	if strings.HasPrefix(name, DBDirPrefix) {
		return loc.FactStoreFile()
	}
	return loc.StoreFile()
}

func exists(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Size() > 0
}

// openState opens the database that holds name.
func openState(loc storeloc.Location, name string) (*sql.DB, error) {
	if loc.Root == "" {
		return nil, fmt.Errorf("no shmem root")
	}
	return openAt(stateDBFile(loc, name))
}

func noSuchTable(err error) bool {
	return err != nil && strings.Contains(err.Error(), "no such table")
}

// ReadState returns the state called name, and whether there is any.
//
// An account that has no database yet is not given one by a
// read: a file an older release left is read where it is.
func ReadState(loc storeloc.Location, name string) ([]byte, bool, error) {
	if loc.Root == "" {
		return nil, false, nil
	}
	if !exists(stateDBFile(loc, name)) {
		data, err := os.ReadFile(stateFile(loc, name))
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return data, err == nil, err
	}
	db, err := openState(loc, name)
	if err != nil {
		// A database that cannot be written (an archived corpus, a
		// read-only mount) cannot be opened this way, and never took an
		// import: an older file beside it is still the state.
		if readOnly(err) {
			if data, ferr := os.ReadFile(stateFile(loc, name)); ferr == nil {
				return data, true, nil
			}
		}
		return nil, false, fmt.Errorf("read %s: %w", name, err)
	}
	defer db.Close()
	data, ok, err := readRow(db, name)
	if err != nil || ok {
		return data, ok, err
	}
	data, ok, _, err = importState(db, loc, name)
	return data, ok, err
}

// readOnly reports an error from writing to a database that cannot be
// written: one on read-only media, or that its user may only read.
func readOnly(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "readonly database") || strings.Contains(msg, "read-only")
}

func readRow(db *sql.DB, name string) ([]byte, bool, error) {
	var data []byte
	err := db.QueryRow(`SELECT value FROM state WHERE name = ?`, name).Scan(&data)
	switch {
	case err == nil:
		if data == nil {
			data = []byte{}
		}
		return data, true, nil
	case errors.Is(err, sql.ErrNoRows), noSuchTable(err):
		return nil, false, nil
	}
	return nil, false, fmt.Errorf("read %s: %w", name, err)
}

// importState brings in the file an older release kept for name, if
// there is one that has not been brought in before, and returns the
// state. brought says whether this call put it in the table.
//
// Another process may bring the file in, and set it aside, between the
// caller finding no row and this looking for the file. So wherever this
// finds no file to import, it reads the row again before saying there is
// no state: a caller told so would write its default over what the
// other process just imported.
func importState(db *sql.DB, loc storeloc.Location, name string) (data []byte, ok, brought bool, err error) {
	again := func() ([]byte, bool, bool, error) {
		data, ok, err := readRow(db, name)
		return data, ok, false, err
	}
	path := stateFile(loc, name)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return again()
	}
	record := "state:" + name
	if done, err := imported(db, record); err != nil {
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	} else if done {
		return again() // a file that reappeared
	}
	// A file that is there and cannot be read is not "no state": the
	// caller would write its default over an opt-out or a grant, and the
	// file would be set aside.
	data, err = os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return again()
	}
	if err != nil {
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	}
	if data == nil {
		data = []byte{}
	}
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		if readOnly(err) {
			// A database that cannot be written (an archived corpus, a
			// read-only mount) never takes the import: its file is the
			// state, read where it is.
			return data, true, false, nil
		}
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	var current []byte
	err = func() error {
		for _, ddl := range []string{stateTable, importsTable} {
			if _, err := c.ExecContext(ctx, ddl); err != nil {
				return err
			}
		}
		// Another process may have imported it, or written the state
		// afresh, since the read above.
		if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO state (name, value, updated_at) VALUES (?, ?, ?)`, name, data, now); err != nil {
			return err
		}
		if _, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO legacy_imports (name, imported_at) VALUES (?, ?)`, record, now); err != nil {
			return err
		}
		return c.QueryRowContext(ctx, `SELECT value FROM state WHERE name = ?`, name).Scan(&current)
	}()
	if err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		if readOnly(err) {
			return data, true, false, nil
		}
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return nil, false, false, fmt.Errorf("import %s: %w", name, err)
	}
	setAside(loc, name)
	if current == nil {
		current = []byte{}
	}
	return current, true, true, nil
}

// setAside moves an imported file into <root>/legacy/. Best effort: the
// import is recorded, so a file left behind is ignored.
func setAside(loc storeloc.Location, name string) {
	dest := filepath.Join(loc.Root, "legacy", filepath.FromSlash(strings.TrimPrefix(name, "@")))
	if err := os.MkdirAll(filepath.Dir(dest), 0700); err != nil {
		return
	}
	_ = os.Rename(stateFile(loc, name), dest)
}

// WriteState replaces the state called name.
func WriteState(loc storeloc.Location, name string, data []byte) error {
	db, err := openState(loc, name)
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	defer db.Close()
	if data == nil {
		data = []byte{}
	}
	now := time.Now().UTC().Format(time.RFC3339)
	const upsert = `INSERT INTO state (name, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(name) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`
	_, err = db.Exec(upsert, name, data, now)
	if noSuchTable(err) {
		if _, err = db.Exec(stateTable); err == nil {
			_, err = db.Exec(upsert, name, data, now)
		}
	}
	if err != nil {
		return fmt.Errorf("write %s: %w", name, err)
	}
	// The row replaces whatever file an older release left.
	retire(db, loc, name)
	return nil
}

// DeleteState removes the state called name. A file an older release
// left for it is set aside too, so it does not come back.
func DeleteState(loc storeloc.Location, name string) error {
	if loc.Root == "" {
		return nil
	}
	if !exists(stateDBFile(loc, name)) {
		err := os.Remove(stateFile(loc, name))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	db, err := openState(loc, name)
	if err != nil {
		return fmt.Errorf("delete %s: %w", name, err)
	}
	defer db.Close()
	if _, err := db.Exec(`DELETE FROM state WHERE name = ?`, name); err != nil && !noSuchTable(err) {
		return fmt.Errorf("delete %s: %w", name, err)
	}
	retire(db, loc, name)
	return nil
}

// retire records the older file of name as dealt with and sets it aside,
// when there is one.
func retire(db *sql.DB, loc storeloc.Location, name string) {
	if _, err := os.Stat(stateFile(loc, name)); err != nil {
		return
	}
	if _, err := db.Exec(importsTable); err != nil {
		return
	}
	if _, err := db.Exec(`INSERT OR IGNORE INTO legacy_imports (name, imported_at) VALUES (?, ?)`,
		"state:"+name, time.Now().UTC().Format(time.RFC3339)); err != nil {
		return
	}
	setAside(loc, name)
}

// ImportState brings in the older files of the given names now, without
// waiting for each to be read. It returns the names it brought in.
func ImportState(loc storeloc.Location, names ...string) ([]string, error) {
	// Grouped by the database each belongs in (see stateDBFile).
	var files []string
	found := map[string][]string{}
	for _, name := range names {
		if _, err := os.Stat(stateFile(loc, name)); err == nil {
			file := stateDBFile(loc, name)
			if found[file] == nil {
				files = append(files, file)
			}
			found[file] = append(found[file], name)
		}
	}
	var did []string
	for _, file := range files {
		in, err := importStates(loc, found[file])
		did = append(did, in...)
		if err != nil {
			return did, err
		}
	}
	return did, nil
}

// importStates brings in names, which all belong in one database.
func importStates(loc storeloc.Location, names []string) ([]string, error) {
	db, err := openState(loc, names[0])
	if err != nil {
		return nil, err
	}
	defer db.Close()
	var did []string
	for _, name := range names {
		if _, ok, err := readRow(db, name); err != nil {
			return did, err
		} else if ok {
			retire(db, loc, name)
			continue
		}
		if _, _, brought, err := importState(db, loc, name); err != nil {
			return did, err
		} else if brought {
			did = append(did, name)
		}
	}
	return did, nil
}

// RevertState writes every row of the state table back to the
// file an older release reads, then drops the table and forgets the
// imports. It returns the names it wrote. Files are written before the
// table is dropped, so a revert that stops can be run again.
func RevertState(loc storeloc.Location) ([]string, error) {
	names, err := revertState(loc, stateDBFile(loc, ""))
	if err != nil || !loc.FactsElsewhere() {
		return names, err
	}
	// The fact store's own state, in the database SHMEM_DB_PATH names.
	more, err := revertState(loc, loc.FactStoreFile())
	return append(names, more...), err
}

func revertState(loc storeloc.Location, path string) ([]string, error) {
	if !exists(path) {
		return nil, nil
	}
	db, err := sql.Open(sqlitedrv.DriverName, path+dsnOptions)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	// Hold the write lock from the first file to the drop, so nothing
	// written meanwhile is left out.
	if _, err := c.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return nil, fmt.Errorf("revert state: %w", err)
	}
	var names []string
	err = func() error {
		rows, err := c.QueryContext(ctx, `SELECT name, value FROM state ORDER BY name`)
		if noSuchTable(err) {
			return nil
		}
		if err != nil {
			return err
		}
		type row struct {
			name string
			data []byte
		}
		var all []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.name, &r.data); err != nil {
				rows.Close()
				return err
			}
			all = append(all, r)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, r := range all {
			file := stateFile(loc, r.name)
			if rest, ok := strings.CutPrefix(r.name, DBDirPrefix); ok {
				// The fact store's own state goes back beside the
				// database it was read from, which SHMEM_DB_PATH may
				// no longer name.
				file = filepath.Join(filepath.Dir(filepath.Dir(path)), filepath.FromSlash(rest))
			}
			if err := writeFile(file, r.data); err != nil {
				return fmt.Errorf("%s: %w", r.name, err)
			}
			names = append(names, r.name)
		}
		if _, err := c.ExecContext(ctx, `DROP TABLE state`); err != nil {
			return err
		}
		_, err = c.ExecContext(ctx, `DELETE FROM legacy_imports WHERE name LIKE 'state:%'`)
		if noSuchTable(err) {
			err = nil
		}
		return err
	}()
	if err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return nil, fmt.Errorf("revert state: %w", err)
	}
	if _, err := c.ExecContext(ctx, `COMMIT`); err != nil {
		_, _ = c.ExecContext(ctx, `ROLLBACK`)
		return nil, fmt.Errorf("revert state: %w", err)
	}
	return names, nil
}

// writeFile replaces path with data by rename, private to the user.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	_, err = tmp.Write(data)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0600)
	}
	if err == nil {
		err = os.Rename(tmp.Name(), path)
	}
	if err != nil {
		os.Remove(tmp.Name())
	}
	return err
}
