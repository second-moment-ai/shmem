// Package usage records how shmem is used, in the store's own shmem.db:
// reads (ask and recall calls), capture hook runs, and the agent sessions
// behind them. See schema.go for the tables and columns.
//
// A read is one activity_log row, the row the store has always written
// for it, carrying the read's usage columns, plus one retrievals row per
// fact it returned. The store writes both, through FactStore.LogRead and
// FactStore.LogReadRetrievals, which call InsertRead and
// InsertRetrievals here. Hook runs that save a fact are written by the
// store in the fact's own transaction; the rest of the writes here (hook
// runs that save nothing, the tool-use joins) open shmem.db directly with
// a short busy timeout and never run the store's migrations. It holds
// ids, counts, timings and enums, and the query text retrievals has
// always held; no answer or fact text. It is local and never syncs.
//
// Every write is best-effort: a read or a hook never fails because a
// usage row could not be written; the row is dropped.
//
// Off switches: SHMEM_USAGE=off stops every write this package adds (the
// usage columns stay empty, and no hook_runs or sessions rows are
// written), while activity_log and retrievals keep their basic rows as
// before; SHMEM_HOOK_RUNS=off stops only the hook_runs rows. Under
// `go test` recording is off unless SHMEM_USAGE=on.
//
// The reader side (OpenReadOnly, Summary) is what `shmem stats` and the
// status line call on every prompt, so it must stay fast to import and
// run: it opens shmem.db read-only (mode=ro), runs no migration, and
// treats a store without the usage schema as having no usage yet. This
// package therefore imports only the standard library and the repo's
// SQLite driver (internal/sqlitedrv). Never import the store, sync,
// remote, llm or qa packages from here; callers translate their own types
// into the plain structs below.
package usage

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// StoreFile is the store's database file inside its facts/ directory.
const StoreFile = "shmem.db"

var (
	CwdGuessWindow    = 30 * time.Minute
	writeBusyTimeout  = 1000 // ms: a direct usage write may wait this long for a lock, then gives up
	readerBusyTimeout = 250  // ms
)

// now is the clock, replaceable in tests.
var now = time.Now

// Enabled reports whether usage recording is on: SHMEM_USAGE=off turns
// it off, SHMEM_USAGE=on forces it on, and otherwise it is on except
// under `go test`, so tests that never isolate their store do not write
// usage rows into a developer's real one. Tests of usage set
// SHMEM_USAGE=on.
func Enabled() bool {
	switch os.Getenv("SHMEM_USAGE") {
	case "off":
		return false
	case "on":
		return true
	}
	return !testing.Testing()
}

// HookRunsEnabled reports whether hook_runs rows are recorded.
func HookRunsEnabled() bool { return Enabled() && os.Getenv("SHMEM_HOOK_RUNS") != "off" }

// Path is shmem.db's path for a store directory: the MemoryDB directory
// every caller resolves (e.g. ~/.shmem/db, or SHMEM_DB_PATH), whose
// facts/ subdirectory holds shmem.db.
func Path(dir string) string { return filepath.Join(dir, "facts", StoreFile) }

// DefaultDir is the store directory a local process uses, resolved the
// way the store resolves it: SHMEM_DB_PATH (or the deprecated
// SHMEM_TREE_PATH), else <SHMEM_ROOT or ~/.shmem>/db. It duplicates
// internal/projects' resolution so readers need not import it.
func DefaultDir() string {
	if p := os.Getenv("SHMEM_DB_PATH"); p != "" {
		return p
	}
	if p := os.Getenv("SHMEM_TREE_PATH"); p != "" {
		return p
	}
	root := os.Getenv("SHMEM_ROOT")
	if root == "" {
		home, _ := os.UserHomeDir()
		root = filepath.Join(home, ".shmem")
	}
	return filepath.Join(root, "db")
}

// DB is a direct handle on a store's shmem.db, for the usage rows written
// or read outside the store.
type DB struct {
	db       *sql.DB
	readOnly bool
	version  int // the usage log schema version found at open
}

// Close closes the handle.
func (d *DB) Close() error {
	if d == nil || d.db == nil {
		return nil
	}
	return d.db.Close()
}

// ErrDisabled is returned by OpenWriter when SHMEM_USAGE=off.
var ErrDisabled = errors.New("usage recording is off (SHMEM_USAGE=off)")

// ErrNoSchema is returned when the store has no usage log schema yet (an
// older store, or one whose migration failed): there is nowhere to write,
// and nothing to read. It wraps os.ErrNotExist, so readers treat it as
// "no usage yet".
var ErrNoSchema = fmt.Errorf("store has no usage log yet: %w", os.ErrNotExist)

// OpenWriter opens dir's shmem.db for a direct usage write. It never
// creates the file: a missing store, or one without the usage schema, is
// an error (ErrNoSchema, or the stat error), and the caller drops its row.
// A store whose usage schema is from an older version of this package is
// brought up to date first (see upgradeSchema), so a direct writer that
// reaches it before the store itself does still writes. A write waits at
// most writeBusyTimeout for the lock.
func OpenWriter(dir string) (*DB, error) {
	if !Enabled() {
		return nil, ErrDisabled
	}
	path := Path(dir)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	dsn := "file:" + path + "?mode=rw&_pragma=busy_timeout(" + strconv.Itoa(writeBusyTimeout) + ")" +
		"&_pragma=synchronous(NORMAL)"
	return open(dsn, false)
}

// OpenReadOnly opens dir's shmem.db for queries, read-only, running no
// migration. A missing file, or a store without the usage schema, is an
// error wrapping os.ErrNotExist, which callers treat as "no usage yet".
func OpenReadOnly(dir string) (*DB, error) {
	path := Path(dir)
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	return open("file:"+path+"?mode=ro&_pragma=busy_timeout("+strconv.Itoa(readerBusyTimeout)+")", true)
}

func open(dsn string, readOnly bool) (*DB, error) {
	sdb, err := sql.Open(sqlitedrv.DriverName, dsn)
	if err != nil {
		return nil, err
	}
	// One connection: the work per open is a few small statements.
	sdb.SetMaxOpenConns(1)
	if !readOnly && !SchemaReady(sdb) {
		upgradeSchema(sdb)
	}
	// Readers accept an older schema (see readerSchemaVersion); writers
	// need the current one.
	need := LogSchemaVersion
	if readOnly {
		need = readerSchemaVersion
	}
	v := schemaVersion(sdb)
	if v < need {
		// Tell a missing schema from a database that cannot be read.
		var n int
		if err := sdb.QueryRow(`SELECT count(*) FROM sqlite_master`).Scan(&n); err != nil {
			sdb.Close()
			return nil, err
		}
		sdb.Close()
		return nil, ErrNoSchema
	}
	return &DB{db: sdb, readOnly: readOnly, version: v}, nil
}

// upgradeSchema runs Migrate on a store whose usage schema is older than
// LogSchemaVersion but present, in a BEGIN IMMEDIATE transaction, the way
// the store does on open (internal/store migrateUsageLog). A store with no
// usage schema at all is left to the store, whose migration also needs
// its own columns in place. The work is small (version 1 to 2 adds a
// column and a partial index: about 10 ms on a store of 120k activity
// rows), and it runs once. Errors leave the store as it was; the caller
// then finds the schema not ready and drops its row, as before.
func upgradeSchema(sdb *sql.DB) {
	var v string
	if err := sdb.QueryRow(`SELECT value FROM log_meta WHERE key = ?`, usageSchemaKey).Scan(&v); err != nil {
		return
	}
	if n, err := strconv.Atoi(v); err != nil || n < 1 || n >= LogSchemaVersion {
		return
	}
	ctx := context.Background()
	c, err := sdb.Conn(ctx)
	if err != nil {
		return
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return
	}
	// Checked again under the write lock: another process may have
	// finished it while this one waited.
	if !SchemaReady(connTX{c}) {
		if err := Migrate(connTX{c}); err != nil {
			_, _ = c.ExecContext(ctx, "ROLLBACK")
			return
		}
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
	}
}

// InsertHookRun is the package InsertHookRun on d.
func (d *DB) InsertHookRun(h HookRun) error { return InsertHookRun(d.db, h) }

// InsertRead is the package InsertRead on d, in its own BEGIN IMMEDIATE
// transaction: InsertRead reads sessions before it inserts, and a
// deferred transaction would fail the insert with SQLITE_BUSY_SNAPSHOT
// when another process commits in between.
func (d *DB) InsertRead(r *Read, row LogRow) error {
	ctx := context.Background()
	c, err := d.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	if err := InsertRead(connTX{c}, r, row); err != nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
		return err
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
		return err
	}
	return nil
}

// connTX adapts a *sql.Conn holding an open transaction to DBTX.
type connTX struct{ c *sql.Conn }

func (x connTX) Exec(q string, args ...any) (sql.Result, error) {
	return x.c.ExecContext(context.Background(), q, args...)
}

func (x connTX) Query(q string, args ...any) (*sql.Rows, error) {
	return x.c.QueryContext(context.Background(), q, args...)
}

func (x connTX) QueryRow(q string, args ...any) *sql.Row {
	return x.c.QueryRowContext(context.Background(), q, args...)
}

// RowAt is the LogRow of a read of kind with status at t, for callers
// (tests, mostly) writing a read row at a given time.
func RowAt(kind, status string, t time.Time) LogRow {
	return LogRow{EventType: kind, Status: status, Timestamp: t.UTC().Format("2006-01-02 15:04:05"), TsMs: t.UnixMilli()}
}

// WithCaller is row with its requester set.
func (row LogRow) WithCaller(user, agent string) LogRow {
	row.CallerUser, row.CallerAgent = user, agent
	return row
}

// TouchSession upserts a sessions row on d.
func (d *DB) TouchSession(sessionID, agent, cwdHash string, t time.Time) error {
	if sessionID == "" {
		return nil
	}
	if t.IsZero() {
		t = now()
	}
	return upsertSession(d.db, sessionID, agent, cwdHash, t.UnixMilli())
}
