// Package store provides SQLite-backed append-only fact storage.
package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/projectname"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
	"github.com/second-moment-ai/shmem/internal/warn"

	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
)

// factColumns is the canonical column list for fact reads/writes. Keep
// the order consistent with scanFact, INSERT statements, and AddBatch's
// prepared statement. New columns added here MUST also be:
//   - added to the schema (createTables / migration)
//   - written in Add and AddBatch
//   - read in scanFact (matching positional order)
//
// busyTimeoutPragma makes writers wait for a competing process's write lock
// instead of failing instantly with "database is locked". Several processes
// share one store in normal operation — capture hooks from parallel agent
// sessions, a long-running shmem-mcp, ad-hoc CLI reads — and SQLite's default
// busy_timeout is 0, so any overlap surfaced as an immediate SQLITE_BUSY.
// It must be set in the DSN, not a one-off `PRAGMA busy_timeout` exec:
// busy_timeout is per-connection, and database/sql pools connections, so an
// exec reaches only the single connection it happened to run on.
const busyTimeoutPragma = "_pragma=busy_timeout(5000)"

// synchronousPragma relaxes fsync to WAL commits' safe level: a commit
// survives a process crash, and only an OS crash or power loss can roll
// back the last ones. Per-connection like busy_timeout, so it too goes in
// the DSN; set by exec, it reached one pooled connection and the rest
// kept the default FULL.
const synchronousPragma = "_pragma=synchronous(NORMAL)"

// The project a fact displays under is its PRIMARY MEMBERSHIP (oldest
// membership row), computed at read time — facts have no project column.
// A fact with no memberships lives in the default project (absence means
// default). See the memberships table and docs/sharing.md.
const factColumns = "id, content, source, timestamp, metadata, caller_user, caller_agent, " +
	"COALESCE((SELECT m.project FROM memberships m WHERE m.fact_id = facts.id ORDER BY julianday(m.ts), m.project LIMIT 1), ''), " +
	"owner_user, remote_id, dedup_key"

// factInsertColumns is the physical column list for INSERT statements
// (no computed project column).
const factInsertColumns = "id, content, source, timestamp, metadata, caller_user, caller_agent, owner_user, remote_id, dedup_key"

// factInsertPlaceholders matches factInsertColumns 1:1.
const factInsertPlaceholders = "?, ?, ?, ?, ?, ?, ?, ?, ?, ?"

// FactStore is an append-only fact store backed by SQLite.
type FactStore struct {
	// sharedCounts caches SharedMembershipCount per project.
	sharedCounts sharedCountCache

	// mu also records, for the idle ranking backfill, when the store is
	// in use in this process (see storeMutex).
	mu   storeMutex
	db   *sql.DB
	path string
	dir  string // the directory Open was given

	// readOnly records that the schema upgrade was skipped because the
	// database could not be written. Reads work normally; writes will fail
	// at the point they are attempted, with SQLite's own error.
	readOnly bool

	// noFactTimes records that fact_times is missing, which happens only on
	// a store too old to have it that was opened read-only, so its
	// migration never ran. Windowed reads then fall back to scanning
	// timestamps in Go.
	noFactTimes bool

	// noArrivals records that fact_arrivals is missing, for the same
	// reason: FactsArrivedAfter then answers ErrNoArrivals and callers
	// page by timestamp.
	noArrivals bool

	// noRankIndex records that the ranking index (see ranking.go) is
	// missing, for the same reason: ranking then reads no stored
	// identifiers or word statistics.
	noRankIndex bool

	// openPace is the open's budget for paced work, until Open's
	// catchUpUptake takes it; nil after.
	openPace *openPace

	// noReadIndex records that the index recall's default exclusion of
	// read facts reads (readIndex) is missing, for the same reason. The
	// searches then skip that exclusion before their cuts, which would
	// scan every fact row on each recall, and leave it to the caller's
	// exact check (see PreCut).
	noReadIndex bool

	// identOverlay caches the identifiers of facts whose fact_idents rows
	// are not written yet (ident_pending; see ranking.go).
	identOverlay identOverlay

	// noFactSession records that fact_session or its backfill table is
	// missing, for the same reason. Neighbour lookups then use time across the store.
	noFactSession bool

	// activityTsMs and retrievalsTsMs record that activity_log and
	// retrievals have their ts_ms column (see log_ts.go), so their writers
	// set it. False when its migration has not run yet; inserts then leave
	// it to the trigger, if another process has added one.
	activityTsMs   bool
	retrievalsTsMs bool

	// usageLog records that the usage log schema (log_usage.go) is in
	// place, so reads log their usage columns and hook runs can be
	// written in a fact's transaction. False when its migration failed or
	// has not run (a read-only store); those writes are then skipped.
	usageLog bool

	// vecTables caches each model's vec table (see vectors.go); vecMu
	// guards it. tempVecSeq numbers temp-schema tables on read-only stores.
	vecMu      sync.Mutex
	vecTables  map[string]vecTable
	tempVecSeq int

	// clearing marks models whose pre-vec0 rows a background goroutine
	// (tracked by bg) is deleting; closing stops it. Guarded by vecMu.
	clearing map[string]bool
	bg       sync.WaitGroup
	closing  chan struct{}

	legacyOnce sync.Once
	legacy     []legacyTime
	legacyErr  error
}

// legacyTime is one fact's timestamp, for stores without fact_times.
type legacyTime struct {
	rid int64
	id  types.FactID
	ts  time.Time
}

// legacyTimes returns every fact's timestamp in time order, for a store
// without fact_times (see noFactTimes). It is read once, from the covering
// idx_facts_created_ts, and kept: such a store is read-only.
func (s *FactStore) legacyTimes() ([]legacyTime, error) {
	s.legacyOnce.Do(func() {
		s.mu.RLock()
		defer s.mu.RUnlock()
		rows, err := s.db.Query(`SELECT rowid, id, timestamp FROM facts`)
		if err != nil {
			s.legacyErr = fmt.Errorf("legacy times: %w", err)
			return
		}
		defer rows.Close()
		for rows.Next() {
			var lt legacyTime
			var id, ts string
			if err := rows.Scan(&lt.rid, &id, &ts); err != nil {
				s.legacyErr = fmt.Errorf("legacy times scan: %w", err)
				return
			}
			t, err := parseTimestamp(ts)
			if err != nil {
				continue
			}
			lt.id, lt.ts = types.FactID(id), t
			s.legacy = append(s.legacy, lt)
		}
		if s.legacyErr = rows.Err(); s.legacyErr != nil {
			return
		}
		sort.Slice(s.legacy, func(i, j int) bool {
			if !s.legacy[i].ts.Equal(s.legacy[j].ts) {
				return s.legacy[i].ts.Before(s.legacy[j].ts)
			}
			return s.legacy[i].rid < s.legacy[j].rid
		})
	})
	return s.legacy, s.legacyErr
}

// ReadOnly reports whether this store was opened against a database the
// process cannot write.
func (s *FactStore) ReadOnly() bool { return s.readOnly }

// openReadOnly opens a database for reads without writing anything. Tries the
// ordinary read-only mode first, then immutable=1, which additionally promises
// SQLite the file will not change so it can skip the -shm handshake entirely.
// immutable is only correct for media that genuinely cannot be written, which
// is exactly the case we have reached by the time this is called.
func openReadOnly(dbPath string) (*sql.DB, error) {
	var lastErr error
	// The file: prefix is required for query parameters to be parsed as
	// parameters at all. Without it SQLite treats the whole string as a
	// filename — "shmem.db?mode=ro" — and tries to create it, which on
	// read-only media fails with the very error we are handling.
	for _, dsn := range []string{
		"file:" + dbPath + "?mode=ro&" + busyTimeoutPragma,
		"file:" + dbPath + "?mode=ro&immutable=1",
	} {
		db, err := sql.Open("sqlite", dsn)
		if err != nil {
			lastErr = err
			continue
		}
		// Force a real read so a broken handle fails here rather than later.
		if err := db.QueryRow("SELECT count(*) FROM facts").Scan(new(int)); err != nil {
			lastErr = err
			_ = db.Close()
			continue
		}
		return db, nil
	}
	return nil, lastErr
}

// isReadOnlyErr reports whether err is SQLite refusing a write because the
// database or its filesystem is read-only. Matched on message text because
// the pure-Go driver does not export the result codes (SQLITE_READONLY = 8,
// SQLITE_CANTOPEN = 14) in a form worth depending on.
func isReadOnlyErr(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	// Deliberately narrow. "unable to open database file" is NOT matched:
	// it also covers a missing directory or a bad path, and treating those
	// as read-only would silently open a store that should have errored.
	// Better to fail loudly on an ambiguous error than to degrade quietly.
	for _, m := range []string{
		"readonly database",
		"read-only database",
		"attempt to write a readonly",
	} {
		if strings.Contains(msg, m) {
			return true
		}
	}
	return false
}

// CurrentSchemaVersion is the on-disk schema this binary reads and
// writes, stamped into every store it opens via PRAGMA user_version.
// The guard in Open refuses any database stamped higher — that DB was
// migrated by a newer shmem and running our migrations against it would
// corrupt it.
//
// Bump this ONLY when a release changes the on-disk schema in a way an
// older binary cannot safely operate on (a dropped/renamed column, a
// new table the old code's migrations would fight). Adding a plain
// IF-NOT-EXISTS table or index that older code simply ignores does not
// warrant a bump. A bump is a one-way gate: once a user's DB is stamped
// vN, no shmem older than vN will open it.
//
// v2: the memberships model (projects are sets of facts). The
// migration backfills into a memberships relation but keeps the old
// project/scope/shared_with columns for pre-guard-binary compatibility
// (see migrateMemberships); the bump makes a v1 guarded binary refuse
// this store rather than read its now-stale columns.
//
// v3: foreign replicas are placed only under their qualified
// "owner/name" membership. Upgrading from v2 drops the redundant bare
// "name" rows older pulls wrote beside it (see
// migrateRedundantBareMemberships); the bump keeps a v2 binary — whose
// `pull --project OWNER/NAME` writes those bare rows — from reopening
// the store and reintroducing them.
//
// v4: embedding vectors move from the `embeddings` table into sqlite-vec
// vec0 tables (see vectors.go), whose delete triggers need the vec0 module
// that older binaries lack: a v3 binary would fail to delete a fact, and
// would re-embed every fact it no longer finds a vector for.
//
// v5: the share ledger and staging are tables of this database; the files
// that held them are imported and set aside. A v4 binary reads those
// files, so it would share and stage against copies nothing reads any
// more. `shmem
// admin migrate --revert` writes the files back and stamps the store v4
// again (see revert.go).
const CurrentSchemaVersion = 5

// newerSchemaErr is the refusal returned when a database is stamped with
// a schema version this binary does not understand.
func newerSchemaErr(dir string, onDisk int) error {
	return fmt.Errorf(
		"database at %s was created by a newer version of shmem "+
			"(on-disk schema v%d, this binary understands v%d) — "+
			"if shmem was just upgraded, restart this agent session so its shmem "+
			"server runs the new binary; otherwise run: shmem upgrade",
		dir, onDisk, CurrentSchemaVersion)
}

// openBusyWait bounds how long Open retries a step that fails with
// SQLITE_BUSY (see retryOpenBusy): busy_timeout's length. Variable so
// tests can change it.
var openBusyWait = 5 * time.Second

// retryOpenBusy runs fn until it succeeds, fails with anything other than
// SQLITE_BUSY, or openBusyWait has passed. SQLite skips the busy handler
// in a few cases, returning SQLITE_BUSY at once: on a store still in
// rollback-journal mode, a connection's first read while another process
// changes the journal mode to WAL is one, which parallel capture hooks on
// a fresh install hit. Without this the open failed with "database is
// locked" and the capture was lost.
func retryOpenBusy(fn func() error) error {
	deadline := time.Now().Add(openBusyWait)
	delay := 2 * time.Millisecond
	for {
		err := fn()
		if err == nil || !sqlitedrv.IsBusy(err) || !time.Now().Add(delay).Before(deadline) {
			return err
		}
		time.Sleep(delay)
		if delay < 50*time.Millisecond {
			delay *= 2
		}
	}
}

// Open opens or creates a FactStore at the given directory.
// Creates shmem.db inside the directory.
func Open(dir string) (*FactStore, error) {
	s, err := openStore(dir)
	if err != nil {
		return nil, err
	}
	s.mu.act = activityFor(dir)
	s.dir = dir
	// Settle the uptake of asks whose window has closed (uptake.go);
	// bounded, and it never fails the open.
	s.catchUpUptake()
	return s, nil
}

func openStore(dir string) (*FactStore, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("create store dir: %w", err)
	}

	dbPath := filepath.Join(dir, "shmem.db")
	db, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&"+busyTimeoutPragma+"&"+synchronousPragma)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}

	// Schema-version guard. shmem stamps PRAGMA user_version with the
	// schema THIS binary writes (see CurrentSchemaVersion). A database
	// stamped NEWER than we understand was migrated by a newer shmem —
	// its on-disk shape may have changed under us (columns dropped,
	// tables added). Running our own migrations against it would try to
	// "upgrade" a schema that is actually ahead of us, re-adding columns
	// a newer release removed and silently corrupting the store. So
	// refuse WITHOUT migrating, and tell the user to upgrade. Databases
	// written before this stamp existed read as 0, which is never newer
	// than us, so they upgrade normally. The read works on read-only
	// media too, so a frozen too-new corpus is refused rather than served
	// with wrong results.
	//
	// The read is retried while it fails with SQLITE_BUSY (see
	// retryOpenBusy): on a store still in rollback-journal mode, the
	// first statement can fail that way at once, without waiting out
	// busy_timeout, while another process opening it switches it to WAL.
	var onDiskVersion int
	if err := retryOpenBusy(func() error {
		return db.QueryRow("PRAGMA user_version").Scan(&onDiskVersion)
	}); err != nil {
		// Reading user_version on a WAL database writes the -shm file, so
		// on genuinely read-only media this fails. That is not fatal: a
		// read-only open runs no migrations and writes no stamp, so it
		// cannot corrupt a newer schema anyway. Defer the too-new check
		// to the read-only handle opened below (which can read it).
		if !isReadOnlyErr(err) {
			db.Close()
			return nil, fmt.Errorf("read schema version: %w", err)
		}
	} else if onDiskVersion > CurrentSchemaVersion {
		db.Close()
		return nil, newerSchemaErr(dir, onDiskVersion)
	}

	// A store handed back to an older release stays that release's until
	// the user says otherwise (see revert.go). Only an older stamp can
	// carry the mark, so a current store pays nothing for the check.
	if onDiskVersion < CurrentSchemaVersion {
		if err := admitReverted(db); err != nil && !isReadOnlyErr(err) {
			db.Close()
			if errors.Is(err, ErrReverted) {
				return nil, err
			}
			return nil, fmt.Errorf("check for a reverted store: %w", err)
		}
	}

	// A store the process cannot write is still perfectly readable, and
	// pointing shmem at one is a supported thing to do: an archived corpus,
	// a read-only mount, a dataset shared read-only with a collaborator.
	//
	// Opening one touches three writes in a row — the WAL pragma, the schema
	// DDL, and the file chmod — and each has to degrade rather than abort.
	// This regressed in v0.2.32: a covering index turned the previously
	// no-op DDL into a real write, and `shmem query` against a read-only
	// corpus started returning "attempt to write a readonly database"
	// instead of results. The WAL pragma has the same hazard and fails even
	// earlier on a genuinely read-only file.
	//
	// So: try each, and on a read-only failure keep the existing on-disk
	// settings and open for reads. Any other failure is still fatal — that
	// means a broken database, where continuing produces worse errors later.
	readOnly := false
	if err := retryOpenBusy(func() error {
		_, err := db.Exec("PRAGMA journal_mode=WAL")
		return err
	}); err != nil {
		if !isReadOnlyErr(err) {
			db.Close()
			return nil, fmt.Errorf("set WAL mode: %w", err)
		}
		readOnly = true
	}

	// Tighten the file modes SQLite just created. SQLite makes shmem.db and
	// its -wal/-shm siblings itself, under the process umask — typically 022,
	// which yields 0644. The 0700 parent above stops other local users
	// traversing in, but the documented guarantee is 0600 on the data files
	// themselves, and that matters the moment the directory is copied, backed
	// up, or restored somewhere with looser parent permissions.
	//
	// Done after the PRAGMAs so the WAL/SHM files exist to be chmod'ed. Not
	// fatal on failure: a store on a filesystem that doesn't support chmod
	// (some network and container mounts) should still work, so this warns
	// rather than refusing to open.
	if !readOnly {
		sqlitedrv.RestrictFileModes(dbPath)
	}

	// Create tables.
	//
	// A store the process cannot write is still perfectly readable, and
	// shmem supports pointing at one — an archived corpus, a read-only
	// mount, a directory shared read-only with a collaborator. Every
	// statement here is IF NOT EXISTS, so on an up-to-date store this is a
	// no-op and SQLite never attempts a write.
	//
	// It stops being a no-op the moment a release adds a table or index:
	// the DDL then needs a write, and a read-only store that opened fine
	// yesterday fails to open at all. That regressed in v0.2.32 when a
	// covering index was added — `shmem query` against a read-only corpus
	// returned "attempt to write a readonly database" instead of results.
	//
	// So a read-only database is not an error. The schema upgrade is
	// skipped with a warning, and the store opens for reads. Any other
	// failure is still fatal: it means a genuinely broken database, and
	// continuing would produce confusing errors later.
	pace := &openPace{}
	if !readOnly {
		if err := migrateSchema(db, onDiskVersion, pace); err != nil {
			if !isReadOnlyErr(err) {
				db.Close()
				return nil, fmt.Errorf("create tables: %w", err)
			}
			readOnly = true
		}
	}

	// migrateSchema stamps a store it upgraded as soon as its steps are
	// recorded (applySchemaSteps); this covers the rest.
	//
	// Stamp the schema version after a successful upgrade, so an OLDER
	// shmem refuses this database (see the guard above) instead of
	// migrating it into an inconsistent shape. Only when it actually
	// changed: `PRAGMA user_version = N` is a real write that bumps
	// data_version, and writing it on every open would invalidate a
	// sibling process's cache (internal/db/cache.go) on each plain
	// read. A store already at the current version needs no write.
	// Write path only; a read-only store keeps whatever stamp it has.
	if !readOnly && onDiskVersion != CurrentSchemaVersion {
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion)); err != nil {
			if !isReadOnlyErr(err) {
				db.Close()
				return nil, fmt.Errorf("stamp schema version: %w", err)
			}
			readOnly = true
		}
	}

	if readOnly {
		// Reading a WAL database normally requires writing its -shm file, so
		// the original handle cannot serve queries either. Reopen read-only:
		// mode=ro for a store whose -shm is present and readable, falling
		// back to immutable=1 for genuinely frozen media (read-only mount,
		// archived corpus) where SQLite must be told the file will not change.
		_ = db.Close()
		ro, err := openReadOnly(dbPath)
		if err != nil {
			return nil, fmt.Errorf("open read-only: %w", err)
		}
		// The too-new guard, on the handle that can read it read-only.
		var rov int
		if verr := ro.QueryRow("PRAGMA user_version").Scan(&rov); verr == nil && rov > CurrentSchemaVersion {
			ro.Close()
			return nil, newerSchemaErr(dir, rov)
		}
		warn.Warnf("store",
			"database is read-only; opened for reads only, schema upgrades skipped (%s)", dir)
		var hasTimes, hasArrivals, hasSession int
		_ = ro.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_times'`).Scan(&hasTimes)
		_ = ro.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_arrivals'`).Scan(&hasArrivals)
		_ = ro.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table' AND name IN ('fact_session', 'fact_session_backfill')`).Scan(&hasSession)
		noRank, err := rankIndexMissing(ro)
		if err != nil {
			noRank = true
		}
		noRead, err := readIndexMissing(ro)
		if err != nil {
			noRead = true
		}
		// One connection: a model with no vec table gets one in the temp
		// schema (see vectors.go), which only its own connection can see.
		ro.SetMaxOpenConns(1)
		return &FactStore{db: ro, path: dir, readOnly: true, noFactTimes: hasTimes == 0, noArrivals: hasArrivals == 0, noFactSession: hasSession < 2, noRankIndex: noRank, noReadIndex: noRead}, nil
	}
	return &FactStore{
		db: db, path: dir, readOnly: false,
		activityTsMs:   hasLogTsColumn(db, "activity_log"),
		retrievalsTsMs: hasLogTsColumn(db, "retrievals"),
		usageLog:       usage.SchemaReady(db),
		openPace:       pace,
	}, nil
}

// createTables is the schema as it stood when numbered steps began (see
// schemaSteps). It runs once per store and is frozen: a schema change
// after it is a new step, since a store already past this one never runs
// it again. TestBaselineSchemaFrozen fails when it changes.
func createTables(db *sql.DB) error {
	_, err := db.Exec(`
		CREATE TABLE IF NOT EXISTS facts (
			id         TEXT PRIMARY KEY,
			content    TEXT NOT NULL,
			source     TEXT NOT NULL,
			timestamp  TEXT NOT NULL,
			metadata   TEXT,
			created_at TEXT NOT NULL DEFAULT (datetime('now'))
		);
		CREATE INDEX IF NOT EXISTS idx_facts_timestamp ON facts(timestamp);
		-- Covering index for AllTimestamps() and legacyTimes(), which read
		-- every fact's (id, timestamp) on stores without fact_times.
		-- Without created_at indexed, that is a full table scan whose cost
		-- scales with total CONTENT bytes rather than row count — SQLite has to
		-- read every page to pull two small columns, then sort. Measured at
		-- 318k facts: 0.5s with ~100-byte facts, 5.1s with 3.8KB facts.
		-- Listing all three columns makes it index-only: no table pages read.
		CREATE INDEX IF NOT EXISTS idx_facts_created_ts ON facts(created_at, timestamp, id);
		CREATE INDEX IF NOT EXISTS idx_facts_source ON facts(source);
		-- Share events (share, unshare and delete bookkeeping) are not
		-- memories, and the counts that leave them out subtract them from
		-- index-only totals. This partial index holds only them, so
		-- finding them never reads a fact row: its WHERE must match
		-- isShareEvent exactly for SQLite to use it.
		CREATE INDEX IF NOT EXISTS idx_facts_share_events ON facts(source, timestamp, id)
			WHERE json_valid(metadata) AND json_extract(metadata, '$.kind') = 'share-event';
		-- The "kind" metadata key, as types.MetaFilter.SQL writes it (the
		-- text must match for SQLite to use the index). Recall leaves out
		-- read facts (kind=read) by default, so every recall looks them
		-- up; with this index that reads the index, not every fact row.
		-- It serves a caller's filter on kind too. It is a whole index,
		-- not a partial one on kind = 'read' like the share events' above:
		-- the filter binds its value, and SQLite uses a partial index only
		-- for a query whose own text implies the index's WHERE. A store
		-- opened read-only may lack it (readIndexMissing).
		CREATE INDEX IF NOT EXISTS ` + readIndex + ` ON facts(` + types.MetaKeyExpr("metadata", readfact.Key) + `);
		-- The read label's earlier key (shmem_kind), for one release: the
		-- relabel on every writable open finds the facts still under it
		-- through this index (migrateReadKind). Development builds made
		-- the same index under the same name, so a store moved between
		-- one and this build is not re-indexed at each switch.
		CREATE INDEX IF NOT EXISTS ` + oldReadIndex + ` ON facts(` + types.MetaKeyExpr("metadata", oldReadKey) + `);

		-- Memberships: which projects a fact belongs to. Projects are
		-- SETS of facts; the fact table carries no project column. A
		-- fact with no membership rows lives in the default project.
		-- Capture into a marked directory adds a membership; sharing
		-- adds a membership readers can reach via grants.
		CREATE TABLE IF NOT EXISTS memberships (
			fact_id TEXT NOT NULL,
			project TEXT NOT NULL,
			actor   TEXT NOT NULL DEFAULT '',
			ts      TEXT NOT NULL,
			PRIMARY KEY (fact_id, project)
		);
		CREATE INDEX IF NOT EXISTS idx_memberships_project ON memberships(project, ts);

		CREATE TABLE IF NOT EXISTS activity_log (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
			event_type   TEXT NOT NULL,
			caller_user  TEXT NOT NULL DEFAULT '',
			caller_agent TEXT NOT NULL DEFAULT '',
			status       TEXT NOT NULL DEFAULT ''
		);
		CREATE INDEX IF NOT EXISTS idx_activity_timestamp ON activity_log(timestamp);
		CREATE INDEX IF NOT EXISTS idx_activity_event ON activity_log(event_type);
	`)
	if err != nil {
		return err
	}
	if err := migrateCallerColumns(db); err != nil {
		return err
	}
	if err := migrateUnifiedColumns(db); err != nil {
		return err
	}
	if err := migrateActivityStatus(db); err != nil {
		return err
	}
	if err := migrateDedupKey(db); err != nil {
		return err
	}
	if err := migrateRetrievals(db); err != nil {
		return err
	}
	if err := migrateFTS5(db); err != nil {
		return err
	}
	if err := migrateFactTimes(db); err != nil {
		return err
	}
	if err := migrateFactArrivals(db); err != nil {
		return err
	}
	if err := migrateRankIndex(db); err != nil {
		return err
	}
	if err := migrateEmbeddings(db); err != nil {
		return err
	}
	return migrateVecModels(db)
}

// openTasks is the schema work every open checks: additions that retry on
// a later open when they fail, backfills paced across opens, and the log
// prune. Each probes first, so a store with nothing pending only reads.
// It sets *p to the open's pace once the paced steps start, so the open's
// later paced work (catchUpUptake) draws on the same budget.
func openTasks(db *sql.DB, p *openPace) error {
	if err := ensureReadIndexes(db); err != nil {
		return err
	}
	// One budget for every paced step below (see openBudget).
	*p = *newOpenPace()
	if err := migrateFactSession(db, p); err != nil {
		return err
	}
	if err := migrateFactMessage(db, p); err != nil {
		return err
	}
	if err := migrateLogTsMs(db, p); err != nil {
		return err
	}
	if err := migrateReadKind(db, p); err != nil {
		return err
	}
	if err := migrateUsageLog(db); err != nil {
		return err
	}
	return pruneLogs(db, p)
}

// migrateFactTimes creates fact_times, each fact's timestamp as UTC
// milliseconds keyed by the fact's rowid, so time windows can be applied
// inside SQL. The timestamp column itself can't be range-compared: it is
// RFC3339 text with mixed offsets and fractional precision, so its string
// order is not time order.
//
// It is a side table, not a column on facts, because facts_fts_au
// re-indexes a fact's content on any UPDATE of facts, and a backfill would
// rewrite the whole full-text index. Triggers keep it in step with writes,
// including writes from older binaries that don't know it exists, so it
// needs no schema-version bump. A timestamp SQLite can't parse gets no row,
// matching the Go side, which can't load such a fact either.
//
// SQLite computes milliseconds the way Go's UnixMilli does (truncating), for
// every format parseTimestamp accepts. Idempotent; the backfill runs only
// when the table is first created.
func migrateFactTimes(db *sql.DB) error {
	// Probe before taking any lock, so every open after the first only
	// reads here.
	need, err := factTimesMissing(db)
	if err != nil || !need {
		return err
	}
	// One transaction, so the table never commits without its backfill: the
	// backfill runs only when the table is new, and a table left empty by an
	// interrupted first open would never be filled. BEGIN IMMEDIATE takes
	// the write lock up front, so a process opening the store at the same
	// moment waits out busy_timeout rather than failing at the upgrade from
	// read to write (see withImmediateTx).
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var existed int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='fact_times'`,
		).Scan(&existed); err != nil {
			return fmt.Errorf("migrate fact_times: probe: %w", err)
		}
		const tsMs = `CAST(round(unixepoch(%s, 'subsec') * 1000) AS INTEGER)`
		newTs := fmt.Sprintf(tsMs, "new.timestamp")
		stmts := []string{
			`CREATE TABLE IF NOT EXISTS fact_times (
				rid   INTEGER PRIMARY KEY,
				ts_ms INTEGER NOT NULL
			)`,
			`CREATE INDEX IF NOT EXISTS idx_fact_times_ts ON fact_times(ts_ms)`,
			`CREATE TRIGGER IF NOT EXISTS fact_times_ai AFTER INSERT ON facts
				WHEN unixepoch(new.timestamp) IS NOT NULL BEGIN
				INSERT OR REPLACE INTO fact_times(rid, ts_ms) VALUES (new.rowid, ` + newTs + `);
			END`,
			`CREATE TRIGGER IF NOT EXISTS fact_times_ad AFTER DELETE ON facts BEGIN
				DELETE FROM fact_times WHERE rid = old.rowid;
			END`,
			`CREATE TRIGGER IF NOT EXISTS fact_times_au AFTER UPDATE OF timestamp ON facts BEGIN
				DELETE FROM fact_times WHERE rid = old.rowid;
				INSERT INTO fact_times(rid, ts_ms) SELECT new.rowid, ` + newTs + `
					WHERE unixepoch(new.timestamp) IS NOT NULL;
			END`,
		}
		// Another process may have created the table while this one waited
		// for the lock; the backfill runs only with the table it creates.
		if existed == 0 {
			// Reads (timestamp, rowid) from idx_facts_timestamp, not the table:
			// timestamp sits after content in each row, so a table scan would
			// read every fact's content to reach it.
			stmts = append(stmts, `INSERT OR REPLACE INTO fact_times(rid, ts_ms)
				SELECT rowid, `+fmt.Sprintf(tsMs, "timestamp")+` FROM facts
				WHERE unixepoch(timestamp) IS NOT NULL`)
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("migrate fact_times: %w", err)
			}
		}
		return nil
	})
}

// factTimesMissing reports whether the store lacks fact_times, its index,
// or any of its triggers, reading only.
func factTimesMissing(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE
		(type='table' AND name='fact_times') OR
		(type='index' AND name='idx_fact_times_ts') OR
		(type='trigger' AND name IN ('fact_times_ai', 'fact_times_ad', 'fact_times_au'))`,
	).Scan(&n); err != nil {
		return false, fmt.Errorf("migrate fact_times: probe: %w", err)
	}
	return n < 5, nil
}

// TimeWindow bounds facts by timestamp, inclusive at both ends. A zero
// bound is open.
//
// Meta, when set, further restricts the searches that take a window to facts
// whose metadata matches it. It rides along with the window because it is
// applied at the same points, inside each search before its limit, but it is
// independent of the bounds: IsZero, Contains and InWindow concern time only.
type TimeWindow struct {
	Since  time.Time
	Before time.Time
	Meta   types.MetaFilter
	// Exclude leaves out the facts it matches (as a MetaFilter matches),
	// after Meta keeps the ones it matches. A fact without the key, or
	// with metadata that is not valid JSON, is not left out.
	// Searches apply it before their cuts; set it from PreCut, and apply
	// the exclusion exactly to what is kept.
	Exclude types.MetaFilter
	// Projects, when not empty, keeps only facts that are members of one
	// of these named projects. Like Meta it is independent of the bounds.
	Projects []string
}

// IsZero reports whether the window has no time bounds. It ignores Meta
// and Exclude.
func (w TimeWindow) IsZero() bool { return w.Since.IsZero() && w.Before.IsZero() }

// Keeps reports whether metadata meta passes w.Meta and w.Exclude.
func (w TimeWindow) Keeps(meta map[string]string) bool {
	return w.Meta.Matches(meta) && (w.Exclude.IsZero() || !w.Exclude.Matches(meta))
}

// metaRowFilter returns a condition on col, a fact rowid, that holds when
// the fact passes w.Meta, w.Exclude and w.Projects, with its arguments, or
// "" when there is none. Each is a subquery over facts: the excluded rowids
// are found by their own lookup (readIndex serves the default exclusion),
// so a fact row is read only if it is excluded.
func (w TimeWindow) metaRowFilter(col string) (string, []any) {
	var parts []string
	var args []any
	if !w.Meta.IsZero() {
		cond, a := w.Meta.SQL("metadata")
		parts = append(parts, col+" IN (SELECT rowid FROM facts WHERE "+cond+")")
		args = append(args, a...)
	}
	if !w.Exclude.IsZero() {
		cond, a := w.Exclude.SQL("metadata")
		parts = append(parts, col+" NOT IN (SELECT rowid FROM facts WHERE "+cond+")")
		args = append(args, a...)
	}
	if len(w.Projects) > 0 {
		marks := strings.TrimSuffix(strings.Repeat("?, ", len(w.Projects)), ", ")
		parts = append(parts, col+" IN (SELECT rowid FROM facts WHERE id IN (SELECT fact_id FROM memberships WHERE project IN ("+marks+")))")
		for _, p := range w.Projects {
			args = append(args, p)
		}
	}
	return strings.Join(parts, " AND "), args
}

// Contains reports whether ts falls inside the window.
func (w TimeWindow) Contains(ts time.Time) bool {
	if !w.Since.IsZero() && ts.Before(w.Since) {
		return false
	}
	if !w.Before.IsZero() && ts.After(w.Before) {
		return false
	}
	return true
}

// msBounds returns the window as inclusive fact_times.ts_ms bounds, widened
// by a millisecond each way so they are a superset of it: SQLite rounds a
// timestamp to the nearest millisecond while UnixMilli truncates, so the two
// can disagree by one. Facts just outside the window can pass; callers that
// need the exact window recheck with Contains.
func (w TimeWindow) msBounds() (lo, hi int64) {
	lo, hi = math.MinInt64, math.MaxInt64
	if !w.Since.IsZero() {
		lo = w.Since.UnixMilli() - 1
	}
	if !w.Before.IsZero() {
		hi = w.Before.UnixMilli() + 1
	}
	return lo, hi
}

// RecentIDs returns up to limit facts in w, newest first (all of them when
// limit <= 0). Facts in the same millisecond come newest-inserted first.
func (s *FactStore) RecentIDs(w TimeWindow, limit int) ([]types.FactID, error) {
	if s.noFactTimes {
		all, err := s.legacyTimes()
		if err != nil {
			return nil, err
		}
		var match, excluded map[types.FactID]bool
		if !w.Meta.IsZero() {
			if match, err = s.metaIDSet(w.Meta); err != nil {
				return nil, err
			}
		}
		if !w.Exclude.IsZero() {
			if excluded, err = s.metaIDSet(w.Exclude); err != nil {
				return nil, err
			}
		}
		var out []types.FactID
		for i := len(all) - 1; i >= 0 && (limit <= 0 || len(out) < limit); i-- {
			if w.Contains(all[i].ts) && (match == nil || match[all[i].id]) && !excluded[all[i].id] {
				out = append(out, all[i].id)
			}
		}
		return out, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	if limit <= 0 {
		limit = -1
	}
	lo, hi := w.msBounds()
	args := []any{lo, hi}
	meta := ""
	if cond, metaArgs := w.metaRowFilter("rid"); cond != "" {
		meta = "AND " + cond
		args = append(args, metaArgs...)
	}
	args = append(args, limit)
	rows, err := s.db.Query(`
		SELECT f.id FROM (
			SELECT rid FROM fact_times WHERE ts_ms BETWEEN ? AND ? `+meta+`
			ORDER BY ts_ms DESC, rid DESC LIMIT ?
		) t JOIN facts f ON f.rowid = t.rid`, args...)
	if err != nil {
		return nil, fmt.Errorf("recent ids: %w", err)
	}
	return scanIDs(rows)
}

// Neighbors returns the facts around id: up to window before it, the fact
// itself, and up to window after, oldest first. When id belongs to a session
// (see migrateFactSession) they are its neighbours within that session, in
// capture order; otherwise they are its neighbours in time across the whole
// store, which mixes in whatever else was captured at the same moment. Nil
// when id has no timestamp row.
func (s *FactStore) Neighbors(id types.FactID, window int) ([]types.FactID, error) {
	if s.noFactTimes {
		all, err := s.legacyTimes()
		if err != nil {
			return nil, err
		}
		for i, lt := range all {
			if lt.id == id {
				var out []types.FactID
				for _, n := range all[max(0, i-window):min(len(all), i+window+1)] {
					out = append(out, n.id)
				}
				return out, nil
			}
		}
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rid, ts int64
	err := s.db.QueryRow(`
		SELECT t.rid, t.ts_ms FROM facts f JOIN fact_times t ON t.rid = f.rowid
		WHERE f.id = ?`, string(id)).Scan(&rid, &ts)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("neighbors: %w", err)
	}
	if ids, ok, err := s.sessionNeighbors(rid, window); err != nil || ok {
		return ids, err
	}
	rows, err := s.db.Query(`
		SELECT f.id FROM (
			SELECT * FROM (
				SELECT rid, ts_ms FROM fact_times WHERE (ts_ms, rid) < (?, ?)
				ORDER BY ts_ms DESC, rid DESC LIMIT ?)
			UNION ALL SELECT ?, ?
			UNION ALL SELECT * FROM (
				SELECT rid, ts_ms FROM fact_times WHERE (ts_ms, rid) > (?, ?)
				ORDER BY ts_ms, rid LIMIT ?)
		) t JOIN facts f ON f.rowid = t.rid
		ORDER BY t.ts_ms, t.rid`, ts, rid, window, rid, ts, ts, rid, window)
	if err != nil {
		return nil, fmt.Errorf("neighbors: %w", err)
	}
	return scanIDs(rows)
}

// readIndex is the index on the "kind" metadata key that recall's
// default exclusion of read facts reads (see createTables).
const readIndex = "idx_facts_meta_kind"

// oldReadIndex indexes the read label's earlier key, shmem_kind, as
// development builds did, for the release that still moves the label off
// it (relabelOldReads). It goes with that key.
const oldReadIndex = "idx_facts_meta_shmem_kind"

// readIndexMissing reports whether readIndex is missing, reading only.
func readIndexMissing(db *sql.DB) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`, readIndex).Scan(&n); err != nil {
		return false, fmt.Errorf("probe %s: %w", readIndex, err)
	}
	return n == 0, nil
}

// ensureReadIndexes creates the indexes on the read label's keys in a
// store that lacks one. The baseline makes both, but a store whose
// baseline ran before the label moved to its current key (a development
// build's) has only the earlier one, and the baseline never runs again.
// It probes first, so a store that has both only reads.
func ensureReadIndexes(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN (?, ?)`,
		readIndex, oldReadIndex).Scan(&n); err != nil {
		return fmt.Errorf("probe read indexes: %w", err)
	}
	if n == 2 {
		return nil
	}
	_, err := db.Exec(`
		CREATE INDEX IF NOT EXISTS ` + readIndex + ` ON facts(` + types.MetaKeyExpr("metadata", readfact.Key) + `);
		CREATE INDEX IF NOT EXISTS ` + oldReadIndex + ` ON facts(` + types.MetaKeyExpr("metadata", oldReadKey) + `);`)
	if err != nil {
		return fmt.Errorf("create read indexes: %w", err)
	}
	return nil
}

// PreCut returns the exclusion a search should apply before its top-N cut
// (TimeWindow.Exclude, AuthorSample.Exclude, NearestVectors' exclude):
// exclude itself, or nil on a store opened read-only without readIndex,
// where the exclusion's subquery would read every fact row on every
// recall. Callers must still apply exclude exactly to what they keep, as
// recall's final selection and ask do; on such a store an excluded fact
// can then take a candidate slot, which costs a slot, not a wrong answer.
func (s *FactStore) PreCut(exclude types.MetaFilter) types.MetaFilter {
	if s.noReadIndex {
		return nil
	}
	return exclude
}

// MetaIDs returns the ids of every fact whose metadata matches m, which
// must not be empty. For a filter on the indexed "kind" key it reads the
// index, not the facts.
func (s *FactStore) MetaIDs(m types.MetaFilter) (map[types.FactID]bool, error) {
	return s.metaIDSet(m)
}

// metaIDSet returns the ids of every fact whose metadata matches m.
func (s *FactStore) metaIDSet(m types.MetaFilter) (map[types.FactID]bool, error) {
	cond, args := m.SQL("metadata")
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT id FROM facts WHERE `+cond, args...)
	if err != nil {
		return nil, fmt.Errorf("facts matching meta: %w", err)
	}
	ids, err := scanIDs(rows)
	if err != nil {
		return nil, fmt.Errorf("facts matching meta: %w", err)
	}
	out := make(map[types.FactID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// MatchingMeta returns which of ids are facts whose metadata matches m.
func (s *FactStore) MatchingMeta(ids []types.FactID, m types.MetaFilter) (map[types.FactID]bool, error) {
	out := make(map[types.FactID]bool, len(ids))
	cond, condArgs := m.SQL("metadata")
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := 0; i < len(ids); i += 500 {
		batch := ids[i:min(i+500, len(ids))]
		placeholders := make([]string, len(batch))
		args := make([]any, 0, len(batch)+len(condArgs))
		for j, id := range batch {
			placeholders[j] = "?"
			args = append(args, string(id))
		}
		args = append(args, condArgs...)
		rows, err := s.db.Query(fmt.Sprintf(`SELECT id FROM facts WHERE id IN (%s) AND %s`,
			joinStrings(placeholders, ","), cond), args...)
		if err != nil {
			return nil, fmt.Errorf("matching meta: %w", err)
		}
		got, err := scanIDs(rows)
		if err != nil {
			return nil, fmt.Errorf("matching meta: %w", err)
		}
		for _, id := range got {
			out[id] = true
		}
	}
	return out, nil
}

// InWindow returns which of ids are facts timestamped within w, exactly.
// fact_times decides every fact outside the window's boundary milliseconds;
// only those sharing a boundary millisecond have their timestamp text read.
func (s *FactStore) InWindow(ids []types.FactID, w TimeWindow) (map[types.FactID]bool, error) {
	out := make(map[types.FactID]bool, len(ids))
	if s.noFactTimes {
		stamps, err := s.Timestamps(ids)
		if err != nil {
			return nil, err
		}
		for id, ts := range stamps {
			out[id] = w.Contains(ts)
		}
		return out, nil
	}
	// msBounds is widened a millisecond each way; the edge zone is every
	// millisecond within one of a bound, where rounding can put a fact on
	// either side.
	lo, hi := w.msBounds()
	var edge []types.FactID
	err := func() error {
		s.mu.RLock()
		defer s.mu.RUnlock()
		for i := 0; i < len(ids); i += 500 {
			batch := ids[i:min(i+500, len(ids))]
			placeholders := make([]string, len(batch))
			args := make([]any, len(batch))
			for j, id := range batch {
				placeholders[j] = "?"
				args[j] = string(id)
			}
			rows, err := s.db.Query(fmt.Sprintf(`
				SELECT f.id, t.ts_ms FROM facts f JOIN fact_times t ON t.rid = f.rowid
				WHERE f.id IN (%s)`, joinStrings(placeholders, ",")), args...)
			if err != nil {
				return fmt.Errorf("in window: %w", err)
			}
			for rows.Next() {
				var id string
				var ms int64
				if err := rows.Scan(&id, &ms); err != nil {
					rows.Close()
					return fmt.Errorf("in window scan: %w", err)
				}
				switch {
				case ms < lo || ms > hi:
				case (lo != math.MinInt64 && ms <= lo+2) || (hi != math.MaxInt64 && ms >= hi-2):
					edge = append(edge, types.FactID(id))
				default:
					out[types.FactID(id)] = true
				}
			}
			err = rows.Err()
			rows.Close()
			if err != nil {
				return fmt.Errorf("in window: %w", err)
			}
		}
		return nil
	}()
	if err != nil {
		return nil, err
	}
	if len(edge) > 0 {
		stamps, err := s.Timestamps(edge)
		if err != nil {
			return nil, err
		}
		for id, ts := range stamps {
			if w.Contains(ts) {
				out[id] = true
			}
		}
	}
	return out, nil
}

// CountTimes returns how many facts have a timestamp row.
func (s *FactStore) CountTimes() (int, error) {
	if s.noFactTimes {
		all, err := s.legacyTimes()
		return len(all), err
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM fact_times`).Scan(&n); err != nil {
		return 0, fmt.Errorf("count times: %w", err)
	}
	return n, nil
}

func scanIDs(rows *sql.Rows) ([]types.FactID, error) {
	defer rows.Close()
	var ids []types.FactID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, rows.Err()
}

// migrateEmbeddings creates the persisted vector store for the embedding
// index and a trigger that drops a fact's vectors when the fact is deleted.
//
// Persisting vectors is what stops the embedding index from re-embedding the
// entire corpus on every process start / cache reload (the pre-persistence
// behavior re-ran the embedder over all facts on each BuildFrom — ruinous for
// a hosted or long-lived process). Keyed by (fact_id, model) so switching
// embedding models re-embeds into a fresh key space rather than mixing vector
// spaces. vec is a little-endian float32 blob.
//
// Superseded by the vec0 tables in vectors.go: a model's rows move there the
// first time this binary uses the model. The table stays for models not yet
// moved, and for the vectors older binaries wrote.
func migrateEmbeddings(db *sql.DB) error {
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS embeddings (
			fact_id TEXT NOT NULL,
			model   TEXT NOT NULL,
			vec     BLOB NOT NULL,
			PRIMARY KEY (fact_id, model)
		)`,
		`CREATE TRIGGER IF NOT EXISTS embeddings_fact_ad AFTER DELETE ON facts BEGIN
			DELETE FROM embeddings WHERE fact_id = old.id;
		END`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate embeddings: %w", err)
		}
	}
	return nil
}

// float32sToBlob serializes a vector as little-endian float32 bytes.
func float32sToBlob(vec []float32) []byte {
	b := make([]byte, 4*len(vec))
	for i, f := range vec {
		binary.LittleEndian.PutUint32(b[i*4:], math.Float32bits(f))
	}
	return b
}

// blobToFloat32s deserializes a little-endian float32 blob.
func blobToFloat32s(b []byte) []float32 {
	vec := make([]float32, len(b)/4)
	for i := range vec {
		vec[i] = math.Float32frombits(binary.LittleEndian.Uint32(b[i*4:]))
	}
	return vec
}

// migrateFTS5 creates the external-content FTS5 index over facts.content
// (BM25 ranking + porter stemming) and the triggers that keep it in sync.
//
// Why external-content: the fts table stores only the inverted index, not a
// copy of the content (that stays in `facts`), so it's storage-cheap. Because
// it's an index over `facts`, it is maintained at WRITE TIME by triggers —
// no rebuild-from-scan on process start, unlike the in-memory KeywordIndex it
// replaces. Facts are insert/delete-only in this system; the UPDATE trigger
// is belt-and-suspenders.
//
// Existing corpora (facts present, fts empty) are backfilled once via FTS5's
// built-in 'rebuild' command. A DB already in sync pays nothing on open.
func migrateFTS5(db *sql.DB) error {
	// Whether the index already existed decides backfill: count(*) on an
	// external-content FTS5 table reads through to the content table, so it
	// can't distinguish "empty index" from "unindexed". Table existence can.
	var existed int
	if err := db.QueryRow(
		`SELECT count(*) FROM sqlite_master WHERE type='table' AND name='facts_fts'`,
	).Scan(&existed); err != nil {
		return fmt.Errorf("migrate fts5: probe: %w", err)
	}

	stmts := []string{
		`CREATE VIRTUAL TABLE IF NOT EXISTS facts_fts USING fts5(
			content,
			content='facts',
			content_rowid='rowid',
			tokenize='porter unicode61'
		)`,
		`CREATE TRIGGER IF NOT EXISTS facts_fts_ai AFTER INSERT ON facts BEGIN
			INSERT INTO facts_fts(rowid, content) VALUES (new.rowid, new.content);
		END`,
		`CREATE TRIGGER IF NOT EXISTS facts_fts_ad AFTER DELETE ON facts BEGIN
			INSERT INTO facts_fts(facts_fts, rowid, content) VALUES('delete', old.rowid, old.content);
		END`,
		`CREATE TRIGGER IF NOT EXISTS facts_fts_au AFTER UPDATE ON facts BEGIN
			INSERT INTO facts_fts(facts_fts, rowid, content) VALUES('delete', old.rowid, old.content);
			INSERT INTO facts_fts(rowid, content) VALUES (new.rowid, new.content);
		END`,
	}
	for _, stmt := range stmts {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate fts5: %w", err)
		}
	}
	// Backfill only when the index is newly created over a non-empty corpus
	// (pre-FTS5 DB). A DB already carrying the index pays nothing; the
	// triggers have kept it current.
	if existed == 0 {
		var factCount int
		if err := db.QueryRow(`SELECT count(*) FROM facts`).Scan(&factCount); err != nil {
			return fmt.Errorf("migrate fts5: count facts: %w", err)
		}
		if factCount > 0 {
			if _, err := db.Exec(`INSERT INTO facts_fts(facts_fts) VALUES('rebuild')`); err != nil {
				return fmt.Errorf("migrate fts5: rebuild: %w", err)
			}
		}
	}
	return nil
}

// KeywordHit is one FTS5 match: the fact ID and its raw BM25 score (lower is
// a better match; unbounded-negative). Score normalization + user boosting is
// the index adapter's job, not the store's.
type KeywordHit struct {
	ID      types.FactID
	Content string
	Source  types.Source
	BM25    float64
}

// KeywordSearch runs a raw FTS5 MATCH expression (built by the caller) and
// returns hits ordered best-first. The caller owns MATCH-string construction
// (tokenization, stopwords, quoting) so this stays a thin store primitive.
func (s *FactStore) KeywordSearch(match string, limit int) ([]KeywordHit, error) {
	return s.KeywordSearchIn(match, limit, TimeWindow{})
}

// KeywordSearchIn is KeywordSearch restricted to facts in w, so the limit
// applies to in-window matches rather than cutting before a filter. The
// window is checked at millisecond resolution (see msBounds).
func (s *FactStore) KeywordSearchIn(match string, limit int, w TimeWindow) ([]KeywordHit, error) {
	if match == "" {
		return nil, nil
	}
	if !w.IsZero() && s.noFactTimes {
		// No fact_times to filter by: search unwindowed and as wide as the
		// default allows, and let the caller's exact filter apply the window.
		// The metadata filter doesn't need fact_times, so it stays.
		w, limit = TimeWindow{Meta: w.Meta, Exclude: w.Exclude}, 0
	}
	if limit <= 0 {
		limit = 1000
	}
	// Rank on the FTS index alone, then hydrate only the survivors.
	//
	// The obvious form of this query — SELECT f.content … FROM facts_fts JOIN
	// facts f … ORDER BY score LIMIT ? — makes SQLite do a primary-key lookup
	// into `facts` for EVERY matched row and push the whole row, content
	// included, through a temp B-tree sorter, just to keep `limit` of them.
	// A query matching 196k rows of ~2.3KB shovels ~450MB through the sorter
	// to return 10 results.
	//
	// That cost is invisible at small scale and dominant at large: measured on
	// a 281k-fact store (963MB), the old form took 1.8-2.4s while the bare
	// MATCH counting the same 196k rows took 0.24s. FTS5 was never the
	// bottleneck; hydration was.
	//
	// The subquery ranks using only (rowid, score) — facts_fts is an
	// external-content table, so this touches no table pages at all — and the
	// outer join looks up exactly `limit` rows. Same rows, same scores, same
	// order: a pure optimization with no effect on what is retrieved.
	//
	//   old: 1.842s warm   new: 0.245s warm   (7.5x)
	//
	args := []any{match}
	if !w.IsZero() {
		lo, hi := w.msBounds()
		args = append(args, lo, hi)
	}
	metaCond, metaArgs := w.metaRowFilter("+rowid")
	args = append(args, metaArgs...)
	args = append(args, limit)
	rows, err := s.db.Query(keywordSearchSQL(!w.IsZero(), metaCond), args...)
	if err != nil {
		return nil, fmt.Errorf("keyword search: %w", err)
	}
	defer rows.Close()
	var hits []KeywordHit
	for rows.Next() {
		var h KeywordHit
		var src string
		if err := rows.Scan(&h.ID, &h.Content, &src, &h.BM25); err != nil {
			return nil, fmt.Errorf("keyword search scan: %w", err)
		}
		h.Source = types.Source(src)
		hits = append(hits, h)
	}
	return hits, rows.Err()
}

// keywordSearchSQL is KeywordSearchIn's query; windowed adds the time window.
//
// The window filters on fact_times, whose ts_ms index covers its rowid, so
// it reads no facts pages either. The unary plus on `+rowid` matters: without
// it SQLite hands the IN list to FTS5 as a rowid constraint, and FTS5 runs the
// whole MATCH once per in-window rowid. Measured at 600k facts with a 7-day
// window (~10k rowids): over 120s, against 0.2s with the plus.
//
// metaCond, when non-empty, is a condition on +rowid from the metadata
// filter and exclusion (see TimeWindow.metaRowFilter), applied the same way
// and with the same plus.
func keywordSearchSQL(windowed bool, metaCond string) string {
	window := ""
	if windowed {
		window = `AND +rowid IN (SELECT rid FROM fact_times WHERE ts_ms BETWEEN ? AND ?)`
	}
	if metaCond != "" {
		window += ` AND ` + metaCond
	}
	return `
		SELECT f.id, f.content, f.source, ranked.score
		FROM (
			SELECT rowid AS rid, bm25(facts_fts) AS score
			FROM facts_fts
			WHERE facts_fts MATCH ? ` + window + `
			ORDER BY score
			LIMIT ?
		) AS ranked
		JOIN facts f ON f.rowid = ranked.rid
		ORDER BY ranked.score`
}

// migrateRetrievals creates the per-fact retrievals telemetry table.
// Each row records that a specific fact was surfaced to a caller by a
// recall_memory / ask_memory / shmem-query / shmem-ask call. Strict
// superset of activity_log: activity_log tells us "shmem was reached
// for"; retrievals tells us "fact X was returned." Foundational for
// the offline-judge experiment (could shmem have answered? was the
// surfaced fact actually useful?) and downstream relevance work.
//
// Idempotent; safe to re-run.
func migrateRetrievals(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS retrievals (
			id           INTEGER PRIMARY KEY AUTOINCREMENT,
			timestamp    TEXT NOT NULL DEFAULT (datetime('now')),
			fact_id      TEXT NOT NULL,
			query_string TEXT,
			event_type   TEXT NOT NULL,
			caller_user  TEXT NOT NULL DEFAULT '',
			caller_agent TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_retrievals_timestamp ON retrievals(timestamp)`,
		`CREATE INDEX IF NOT EXISTS idx_retrievals_fact_id ON retrievals(fact_id)`,
		`CREATE INDEX IF NOT EXISTS idx_retrievals_event ON retrievals(event_type)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("migrate retrievals: %w", err)
		}
	}
	return nil
}

// migrateDedupKey adds the dedup_key column + unique partial index
// used by hosted-mode sync to make replicated inserts idempotent.
// A client that re-uploads the same fact (after a crash mid-migration,
// or a normal retry of a pending-queue entry) passes the same
// dedup_key both times; the second insert is a no-op and the server
// returns the original fact's ID. NULL dedup_keys (the local-only
// case) are unconstrained — that's the partial-index semantic.
//
// Idempotent; safe to re-run.
func migrateDedupKey(db *sql.DB) error {
	return addColumnOnce(db, "facts", "dedup_key", "migrate dedup_key", []string{
		`ALTER TABLE facts ADD COLUMN dedup_key TEXT`,
		`CREATE UNIQUE INDEX IF NOT EXISTS idx_facts_dedup_key ON facts(dedup_key) WHERE dedup_key IS NOT NULL`,
	})
}

// addColumnOnce runs stmts, which add column col to table and whatever
// goes with it, unless col is already there. The check is repeated under
// BEGIN IMMEDIATE, and stmts run in that transaction: two processes
// opening a store at once (parallel capture hooks on a fresh install)
// both see the column missing, and without the second check the later
// one's ALTER failed with "duplicate column" and so did its open. The
// first check reads only, so an open of an up-to-date store takes no
// lock here. what prefixes errors.
func addColumnOnce(db *sql.DB, table, col, what string, stmts []string) error {
	has, err := columnExists(db, table, col)
	if err != nil {
		return fmt.Errorf("%s: %w", what, err)
	}
	if has {
		return nil
	}
	return withImmediateTx(db, func(c *sql.Conn) error {
		ctx := context.Background()
		var n int
		if err := c.QueryRowContext(ctx,
			`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, col,
		).Scan(&n); err != nil {
			return fmt.Errorf("%s: %w", what, err)
		}
		if n > 0 {
			return nil
		}
		for _, stmt := range stmts {
			if _, err := c.ExecContext(ctx, stmt); err != nil {
				return fmt.Errorf("%s: %w", what, err)
			}
		}
		return nil
	})
}

// columnExists reports, reading only, whether table has column col.
func columnExists(db *sql.DB, table, col string) (bool, error) {
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM pragma_table_info(?) WHERE name = ?`, table, col).Scan(&n); err != nil {
		return false, err
	}
	return n > 0, nil
}

// migrateActivityStatus adds the `status` column to activity_log so
// each ask/recall row can carry an outcome tag (succeeded / no_facts /
// llm_unavailable / failed). Older rows backfill to ” which the
// reader code treats as "outcome unknown" — pre-fix rows were only
// ever written on the success path, so ” effectively means
// "succeeded" historically. Idempotent; safe to re-run.
func migrateActivityStatus(db *sql.DB) error {
	return addColumnOnce(db, "activity_log", "status", "migrate activity_log status", []string{
		`ALTER TABLE activity_log ADD COLUMN status TEXT NOT NULL DEFAULT ''`,
	})
}

// migrateUnifiedColumns adds owner_user / remote_id columns to the facts
// table if they don't exist (introduced for the unified-memory model,
// #62). The project / scope / shared_with columns that earlier revisions
// added here are retired: projects are membership rows now (see
// migrateMemberships), and scope/shared_with were write-time stamps the
// sharing model replaced with derived state (grants + the ledger).
func migrateUnifiedColumns(db *sql.DB) error {
	// Keyed on owner_user, the first column added: the two columns are
	// added in one transaction, so either both are there or neither is.
	return addColumnOnce(db, "facts", "owner_user", "migrate unified columns", []string{
		`ALTER TABLE facts ADD COLUMN owner_user TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE facts ADD COLUMN remote_id TEXT NOT NULL DEFAULT ''`,
		// Backfill for stores created before the covering index existed.
		`CREATE INDEX IF NOT EXISTS idx_facts_created_ts ON facts(created_at, timestamp, id)`,
		`UPDATE facts SET owner_user = caller_user WHERE owner_user = '' AND caller_user != ''`,
	})
}

// migrateMemberships converts a legacy tagged store to the memberships
// model: every non-default project tag becomes a membership row, then
// the project / scope / shared_with columns are dropped. Idempotent —
// a store without a project column (fresh, or already migrated) is a
// no-op. This is the formal migration for existing databases: content
// is untouched, and every fact keeps its project through the backfill
// (a tag of "" or 'default' becomes membership-absence, which IS the
// default project in the new model).
func migrateMemberships(db *sql.DB) error {
	// EXPAND phase of an expand/contract migration. Backfill existing
	// project tags into membership rows, and DELIBERATELY LEAVE the
	// project/scope/shared_with columns (and their indexes) in place.
	//
	// Keeping the columns is what lets a much older, pre-schema-guard
	// shmem still open this store: its own migrations probe `SELECT
	// project`, find the column present, and no-op — instead of trying
	// to re-add columns the new model removed and corrupting the store
	// (the exact failure the guard in Open and this change together
	// prevent). shmem now reads and writes the memberships relation and
	// ignores these columns; a later release drops them (the CONTRACT
	// phase) once the fleet is past the pre-guard era.
	//
	// The columns older DBs carry are created NOT NULL DEFAULT, so the
	// current column-free inserts fill them with defaults — no constraint
	// break.
	//
	// A plain idempotent backfill: no schema mutation, so no transaction
	// or concurrent-open guard is needed (INSERT OR IGNORE is safe to
	// run twice). A fresh store has no project column and skips it.
	//
	// Open runs this only on a store below v2 (one that predates the
	// memberships model). The legacy column is never cleared and nothing
	// has written it since, so re-running the backfill on a migrated
	// store would resurrect every bare membership deliberately removed
	// since (an unshare, move, or rename).
	var dummy string
	if err := db.QueryRow(`SELECT project FROM facts LIMIT 1`).Scan(&dummy); err != nil && err != sql.ErrNoRows {
		return nil // no project column: fresh store, nothing to backfill
	}
	//
	// The backfill must not write a row a later migration deliberately
	// removes: a bare tag on a fact that already holds the qualified
	// "<owner_user>/<project>" membership is the redundant replica
	// placement migrateRedundantBareMemberships deletes, and re-adding
	// it would pin the replica against its owner's retractions again.
	if _, err := db.Exec(
		`INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts)
		 SELECT id, project, caller_user, timestamp FROM facts
		 WHERE project != '' AND project != 'default'
		   AND NOT (
			instr(project, '/') = 0 AND owner_user != '' AND EXISTS (
				SELECT 1 FROM memberships q
				WHERE q.fact_id = facts.id
				  AND q.project = facts.owner_user || '/' || facts.project
			)
		   )`); err != nil {
		return fmt.Errorf("migrate memberships: %w", err)
	}
	return nil
}

// migrateRedundantBareMemberships deletes a bare membership (fact, X)
// when the same fact also holds the qualified membership
// "<owner_user>/X" — the placement a foreign space's replica is meant to
// have. Two older paths wrote the bare row beside it: `pull --project
// OWNER/NAME`, whose server-side results are tagged with the bare NAME,
// and the memberships backfill (migrateMemberships), which turned such
// pulled copies' legacy project tags into bare rows. The bare row is
// not just clutter: it keeps the replica placed after its owner
// retracts it from OWNER/X, so the refcount delete never fires.
//
// Only the exact redundant pair is touched. A bare-only row is the
// fact's real placement (a teammate's fact shared into one of the
// caller's own projects), and a fact whose qualified row names some
// other owner is not the same space. Facts themselves are never
// deleted here — a replica that loses its bare row still holds the
// qualified one — so the FTS and embedding indexes (keyed on facts)
// need nothing. Idempotent.
func migrateRedundantBareMemberships(db *sql.DB) error {
	if _, err := db.Exec(`
		DELETE FROM memberships
		WHERE instr(project, '/') = 0
		  AND EXISTS (
			SELECT 1 FROM facts f
			JOIN memberships q ON q.fact_id = f.id
			WHERE f.id = memberships.fact_id
			  AND f.owner_user != ''
			  AND q.project = f.owner_user || '/' || memberships.project
		  )`); err != nil {
		return fmt.Errorf("migrate redundant bare memberships: %w", err)
	}
	return nil
}

// migrateCallerColumns adds caller_user and caller_agent columns if they don't exist,
// and backfills from JSON metadata.
func migrateCallerColumns(db *sql.DB) error {
	// Keyed on caller_user, the first column added; everything below
	// commits together.
	return addColumnOnce(db, "facts", "caller_user", "migrate caller columns", []string{
		`ALTER TABLE facts ADD COLUMN caller_user TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE facts ADD COLUMN caller_agent TEXT NOT NULL DEFAULT ''`,
		`CREATE INDEX IF NOT EXISTS idx_facts_caller_user ON facts(caller_user)`,
		`CREATE INDEX IF NOT EXISTS idx_facts_caller_agent ON facts(caller_agent)`,
		// Backfill from metadata JSON.
		`UPDATE facts SET
			caller_user = COALESCE(json_extract(metadata, '$.caller_user'), ''),
			caller_agent = COALESCE(json_extract(metadata, '$.caller_agent'), '')
		WHERE metadata IS NOT NULL AND metadata != ''`,
	})
}

// Add inserts a fact into the store.
func (s *FactStore) Add(fact types.Fact) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := insertFactRow(s.db, fact); err != nil {
		return err
	}
	s.indexRankingAfterWrite(1)
	return nil
}

// LogFn writes usage rows inside a fact's transaction (see AddWithLog).
type LogFn = func(usage.DBTX) error

// addWithLogBeforeCommit, when set, runs just before AddWithLog commits,
// and an error from it fails the transaction. Tests use it.
var addWithLogBeforeCommit func() error

// AddWithLog is Add with a usage row written in the fact's own
// transaction: logFn runs after the fact and its memberships are
// inserted, and they commit together, or none of them does when the
// transaction fails. logFn's own failure is best-effort: its writes are
// rolled back to a savepoint and the fact still commits. logFn is skipped
// (and Add used) when the store does not write usage. logged reports
// whether logFn's writes committed with the fact.
//
// The transaction is BEGIN IMMEDIATE (withImmediateTx), not db.Begin's
// deferred BEGIN. In a deferred transaction the fact's INSERT, on a
// connection's first use of facts_fts (every capture hook's, as each is
// a fresh process), reads the database before it writes, and that read
// stays open because the transaction is explicit; the INSERT's upgrade
// to the write lock then fails at once with SQLITE_BUSY when another
// process holds it, as SQLite does not run the busy handler for a
// read-to-write upgrade. Add's autocommit INSERT never had that read
// open, so it waited out busy_timeout. IMMEDIATE takes the write lock
// before any statement, waiting out busy_timeout as Add does.
func (s *FactStore) AddWithLog(fact types.Fact, logFn LogFn) (logged bool, err error) {
	if logFn == nil || !s.usageWrites() {
		return false, s.Add(fact)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var rowErr error
	err = withImmediateTx(s.db, func(c *sql.Conn) error {
		x := connTX{c}
		if rowErr = insertFactRow(x, fact); rowErr != nil {
			return rowErr
		}
		if _, err := x.Exec(`SAVEPOINT usage_log`); err == nil {
			if lerr := logFn(x); lerr != nil {
				if _, rerr := x.Exec(`ROLLBACK TO usage_log`); rerr != nil {
					// The savepoint is gone: logFn's error rolled back
					// the whole transaction, fact and all, as SQLite
					// does on SQLITE_FULL, IOERR or NOMEM.
					return errTxGone
				}
			} else {
				logged = true
			}
			_, _ = x.Exec(`RELEASE usage_log`)
		}
		if addWithLogBeforeCommit != nil {
			return addWithLogBeforeCommit()
		}
		return nil
	})
	if errors.Is(err, errTxGone) {
		// Insert the fact alone, in a fresh transaction, so a log
		// failure never loses a fact.
		if err := insertFactTx(s.db, fact); err != nil {
			return false, err
		}
		s.indexRankingAfterWrite(1)
		return false, nil
	}
	if err != nil {
		if rowErr != nil {
			return false, rowErr // already "insert fact: ..."
		}
		return false, fmt.Errorf("insert fact: %w", err)
	}
	s.indexRankingAfterWrite(1)
	return logged, nil
}

// errTxGone is AddWithLog's signal that SQLite rolled back its whole
// transaction under logFn.
var errTxGone = errors.New("usage log rolled back the transaction")

// insertFactTx inserts fact and its initial membership in a BEGIN
// IMMEDIATE transaction of their own (see AddWithLog for why not
// deferred).
func insertFactTx(db *sql.DB, fact types.Fact) error {
	var rowErr error
	err := withImmediateTx(db, func(c *sql.Conn) error {
		rowErr = insertFactRow(connTX{c}, fact)
		return rowErr
	})
	if err != nil && rowErr == nil {
		return fmt.Errorf("insert fact: %w", err)
	}
	return err
}

// insertFactRow inserts fact and its initial membership through x.
func insertFactRow(x interface {
	Exec(string, ...any) (sql.Result, error)
}, fact types.Fact) error {
	fact.Metadata = readfact.LabelCapture(fact.Metadata, fact.Content)
	var metaJSON []byte
	if len(fact.Metadata) > 0 {
		var err error
		metaJSON, err = json.Marshal(fact.Metadata)
		if err != nil {
			return fmt.Errorf("marshal metadata: %w", err)
		}
	}

	_, err := x.Exec(
		`INSERT INTO facts (`+factInsertColumns+`) VALUES (`+factInsertPlaceholders+`)`,
		insertArgs(fact, metaJSON)...,
	)
	if err != nil {
		return fmt.Errorf("insert fact: %w", err)
	}
	for _, project := range membershipsFor(fact) {
		// Membership ts is INSERTION time in UTC, not the fact's own
		// timestamp: sync cursors page on membership time (an imported
		// old fact must still replicate), and mixed-offset RFC3339
		// strings don't sort chronologically.
		if _, err := x.Exec(
			`INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts) VALUES (?, ?, ?, ?)`,
			string(fact.ID), project, fact.CallerUser, time.Now().UTC().Format(time.RFC3339Nano),
		); err != nil {
			return fmt.Errorf("insert membership: %w", err)
		}
	}
	return nil
}

// insertArgs returns the positional argument list for a fact INSERT. Order
// MUST match factColumns. Centralizes the per-column normalization (defaults
// for empty scope, owner_user, etc.) so Add and AddBatch stay in lockstep.
func insertArgs(fact types.Fact, metaJSON []byte) []any {
	ownerUser := fact.OwnerUser
	if ownerUser == "" {
		// Single-player invariant: writer is owner. The team server overrides
		// this from the auth token before insert.
		ownerUser = fact.CallerUser
	}
	// dedup_key is stored as SQL NULL when empty so the partial-unique
	// index doesn't constrain pure-local-mode rows.
	var dedupKey any
	if fact.DedupKey != "" {
		dedupKey = fact.DedupKey
	}
	return []any{
		string(fact.ID),
		fact.Content,
		string(fact.Source),
		fact.Timestamp.Format(time.RFC3339Nano),
		nullableString(metaJSON),
		fact.CallerUser,
		fact.CallerAgent,
		ownerUser,
		fact.RemoteID,
		dedupKey,
	}
}

// membershipsFor renders the initial membership a fact's transient
// Project field addresses ("" and "default" mean the default project —
// no row at all).
func membershipsFor(fact types.Fact) []string {
	if projectname.IsDefault(fact.Project) {
		return nil
	}
	return []string{fact.Project}
}

// AddBatch inserts multiple facts in a single transaction.
func (s *FactStore) AddBatch(facts []types.Fact) error {
	if len(facts) == 0 {
		return nil // no write lock to wait for
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// BEGIN IMMEDIATE, not a deferred transaction: the first insert on a
	// new connection reads the schema, which leaves the transaction
	// holding a read snapshot, and SQLite won't wait out busy_timeout to
	// turn a reader into a writer. While another process held the write
	// lock, even for a few milliseconds, the whole batch failed at once
	// with "database is locked". Taking the write lock first waits for it.
	// Membership ts is INSERTION time in UTC (see Add); a per-row
	// nanosecond offset keeps batch order stable under the ts sort.
	batchNow := time.Now().UTC()
	err := withImmediateTx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		stmt, err := c.PrepareContext(ctx, `INSERT INTO facts (`+factInsertColumns+`) VALUES (`+factInsertPlaceholders+`)`)
		if err != nil {
			return fmt.Errorf("prepare insert: %w", err)
		}
		defer stmt.Close()
		mstmt, err := c.PrepareContext(ctx, `INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts) VALUES (?, ?, ?, ?)`)
		if err != nil {
			return fmt.Errorf("prepare membership insert: %w", err)
		}
		defer mstmt.Close()
		for i, fact := range facts {
			fact.Metadata = readfact.LabelCapture(fact.Metadata, fact.Content)
			var metaJSON []byte
			if len(fact.Metadata) > 0 {
				if metaJSON, err = json.Marshal(fact.Metadata); err != nil {
					return fmt.Errorf("marshal metadata: %w", err)
				}
			}
			if _, err = stmt.ExecContext(ctx, insertArgs(fact, metaJSON)...); err != nil {
				return fmt.Errorf("insert fact %s: %w", fact.ID, err)
			}
			for _, project := range membershipsFor(fact) {
				if _, err = mstmt.ExecContext(ctx, string(fact.ID), project, fact.CallerUser, batchNow.Add(time.Duration(i)).Format(time.RFC3339Nano)); err != nil {
					return fmt.Errorf("insert membership %s: %w", fact.ID, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.indexRankingAfterWrite(len(facts))
	return nil
}

// RenameProject updates the project tag on every fact matching `from`,
// setting it to `to`. Returns the number of rows affected. Used by
// `shmem admin project rename` in the unified-memory model.
func (s *FactStore) RenameProject(from, to string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// "default" is the ABSENCE of membership rows, so both directions
	// need special cases: renaming FROM default materializes rows for
	// every membership-less fact, and renaming TO default deletes the
	// source rows (writing the literal string 'default' would create
	// facts no project filter can see).
	if projectname.IsDefault(from) {
		result, err := s.db.Exec(
			`INSERT OR IGNORE INTO memberships (fact_id, project, actor, ts)
			 SELECT id, ?, caller_user, ? FROM facts
			 WHERE id NOT IN (SELECT fact_id FROM memberships)`,
			to, time.Now().UTC().Format(time.RFC3339Nano),
		)
		if err != nil {
			return 0, fmt.Errorf("rename project: %w", err)
		}
		rows, _ := result.RowsAffected()
		return int(rows), nil
	}
	if projectname.IsDefault(to) {
		result, err := s.db.Exec(`DELETE FROM memberships WHERE project = ?`, from)
		if err != nil {
			return 0, fmt.Errorf("rename project: %w", err)
		}
		rows, _ := result.RowsAffected()
		return int(rows), nil
	}
	// UPDATE OR IGNORE + cleanup DELETE: a fact already in both source
	// and target merges (the PK collision row is dropped) instead of
	// aborting the whole rename.
	result, err := s.db.Exec(
		`UPDATE OR IGNORE memberships SET project = ? WHERE project = ?`,
		to, from,
	)
	if err != nil {
		return 0, fmt.Errorf("rename project: %w", err)
	}
	rows, _ := result.RowsAffected()
	if _, err := s.db.Exec(`DELETE FROM memberships WHERE project = ?`, from); err != nil {
		return 0, fmt.Errorf("rename project: %w", err)
	}
	return int(rows), nil
}

// FactCountsByProject returns a map of project tag → fact count for every
// distinct project tag present in the store, with "" counting the facts in
// no project. Tags that have never been used (registered in projects.json
// but with zero facts) are not in the returned map; callers can union with
// the registry to show those.
//
// Share events (kind=share-event: share, unshare and delete bookkeeping)
// are not counted. Each share places one in its target, so counting them
// reported a one-fact share as two facts.
func (s *FactStore) FactCountsByProject() (map[string]int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Index-only totals, then the share events among them (from their
	// partial index) taken off. A project whose rows are all share events
	// comes back with 0; callers that list projects drop it
	// (projectname.FoldCounts).
	out := make(map[string]int)
	add := func(q string, sign int) error {
		rows, err := s.db.Query(q)
		if err != nil {
			return fmt.Errorf("count facts by project: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var project string
			var count int
			if err := rows.Scan(&project, &count); err != nil {
				return err
			}
			out[project] += sign * count
		}
		return rows.Err()
	}
	if err := add(`SELECT project, COUNT(*) FROM memberships GROUP BY project
		UNION ALL
		SELECT '', COUNT(*) FROM facts WHERE id NOT IN (SELECT fact_id FROM memberships) HAVING COUNT(*) > 0`, 1); err != nil {
		return nil, err
	}
	if err := add(`SELECT project, COUNT(*) FROM memberships
		WHERE fact_id IN (SELECT id FROM facts WHERE `+isShareEvent+`) GROUP BY project
		UNION ALL
		SELECT '', COUNT(*) FROM facts WHERE `+isShareEvent+` AND id NOT IN (SELECT fact_id FROM memberships)
		HAVING COUNT(*) > 0`, -1); err != nil {
		return nil, err
	}
	if out[""] <= 0 {
		delete(out, "") // no facts in no project
	}
	return out, nil
}

// isShareEvent is a WHERE condition on facts that holds for share events
// (kind=share-event: share, unshare and delete bookkeeping), which are not
// memories. It matches idx_facts_share_events' WHERE exactly, so queries
// that use it read only that index. Use it on the unaliased facts table.
const isShareEvent = `json_valid(metadata) AND json_extract(metadata, '$.kind') = 'share-event'`

// notShareEvent leaves share events out, for queries that read fact rows
// anyway. Metadata that is NULL or not JSON is not a share event.
const notShareEvent = `IFNULL(CASE WHEN json_valid(facts.metadata) THEN json_extract(facts.metadata, '$.kind') END, '') != 'share-event'`

// Delete removes a fact by ID. Returns true if the fact existed.
func (s *FactStore) Delete(id types.FactID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return deleteFactOn(s.db, id)
}

func deleteFactOn(q querier, id types.FactID) (bool, error) {
	result, err := q.Exec(`DELETE FROM facts WHERE id = ?`, string(id))
	if err != nil {
		return false, fmt.Errorf("delete fact: %w", err)
	}
	if _, err := q.Exec(`DELETE FROM memberships WHERE fact_id = ?`, string(id)); err != nil {
		return false, fmt.Errorf("delete memberships: %w", err)
	}
	rows, _ := result.RowsAffected()
	return rows > 0, nil
}

// AllBefore returns facts with timestamp strictly before t, optionally
// scoped to a project. Used by the bulk-prune path.
func (s *FactStore) AllBefore(before time.Time, project string) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var rows *sql.Rows
	var err error
	// datetime() on both sides for the same reason as FactsSince: the
	// column holds mixed offsets, and a lexicographic `<` would select
	// facts that are actually newer than the cutoff — destructive here,
	// since this feeds the prune path.
	ts := before.UTC().Format(time.RFC3339Nano)
	if project != "" {
		cond, condArgs := projectCondition(project)
		rows, err = s.db.Query(
			`SELECT `+factColumns+` FROM facts WHERE datetime(timestamp) < datetime(?) AND `+cond+` ORDER BY datetime(timestamp)`,
			append([]any{ts}, condArgs...)...,
		)
	} else {
		rows, err = s.db.Query(
			`SELECT `+factColumns+` FROM facts WHERE datetime(timestamp) < datetime(?) ORDER BY datetime(timestamp)`,
			ts,
		)
	}
	if err != nil {
		return nil, fmt.Errorf("all before: %w", err)
	}
	defer rows.Close()
	return scanFacts(rows)
}

// Timestamps returns the timestamp of each id that exists, without loading
// fact content. Unknown ids are absent from the result.
func (s *FactStore) Timestamps(ids []types.FactID) (map[types.FactID]time.Time, error) {
	out := make(map[types.FactID]time.Time, len(ids))
	if len(ids) == 0 {
		return out, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Batched to stay under SQLite's variable limit, as in GetMany.
	batchSize := 500
	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[i:end]

		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for j, id := range batch {
			placeholders[j] = "?"
			args[j] = string(id)
		}

		rows, err := s.db.Query(
			fmt.Sprintf(`SELECT id, timestamp FROM facts WHERE id IN (%s)`, joinStrings(placeholders, ",")),
			args...,
		)
		if err != nil {
			return nil, fmt.Errorf("timestamps: %w", err)
		}
		for rows.Next() {
			var id, ts string
			if err := rows.Scan(&id, &ts); err != nil {
				rows.Close()
				return nil, fmt.Errorf("timestamps scan: %w", err)
			}
			// A row Get could not load is absent, not an error, so callers
			// that used to skip unloadable facts still skip them.
			parsed, err := parseTimestamp(ts)
			if err != nil {
				continue
			}
			out[types.FactID(id)] = parsed
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("timestamps: %w", err)
		}
	}
	return out, nil
}

// Get retrieves a fact by ID. Returns nil if not found.
func (s *FactStore) Get(id types.FactID) (*types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return getFactOn(s.db, id)
}

func getFactOn(q querier, id types.FactID) (*types.Fact, error) {
	row := q.QueryRow(
		`SELECT `+factColumns+` FROM facts WHERE id = ?`,
		string(id),
	)
	return scanFact(row)
}

// FindByDedupKey returns the fact with the given dedup_key, or (nil, nil)
// if no row matches. Used by the server-side AddMemory path to make
// replicated inserts idempotent: a client retrying a queued write
// passes the same dedup_key, and the server returns the existing
// fact's ID instead of double-inserting. Empty key returns (nil, nil)
// — the partial unique index doesn't constrain NULL dedup_keys, so a
// blank lookup would be ambiguous.
func (s *FactStore) FindByDedupKey(key string) (*types.Fact, error) {
	if key == "" {
		return nil, nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return findByDedupKeyOn(s.db, key)
}

func findByDedupKeyOn(q querier, key string) (*types.Fact, error) {
	if key == "" {
		return nil, nil
	}
	row := q.QueryRow(
		`SELECT `+factColumns+` FROM facts WHERE dedup_key = ?`,
		key,
	)
	return scanFact(row)
}

// MarkDedupKey records key on fact id when the row has none yet: the
// key a push delivered it under, so the fact reads as pushed. A row
// that already has a key is untouched, as is one whose key another row
// holds (OR IGNORE: the partial unique index would reject it). Reports
// whether the row changed.
func (s *FactStore) MarkDedupKey(id types.FactID, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(
		`UPDATE OR IGNORE facts SET dedup_key = ? WHERE id = ? AND dedup_key IS NULL`,
		key, string(id),
	)
	if err != nil {
		return false, fmt.Errorf("mark dedup key: %w", err)
	}
	rows, _ := result.RowsAffected()
	return rows > 0, nil
}

// FactsSince returns facts whose timestamp is strictly greater than the
// given cutoff, ordered by timestamp ascending. limit caps the number
// of rows returned (0 means no limit; in practice callers pass a
// finite limit since this powers the sync-pull batched call). Project
// scoping is applied when project != "" — empty means "all projects."
//
// This is the hot-path read for hosted-mode sync: when a client pulls
// "what's new since my last_sync_timestamp", the server runs this
// query against its FactStore and returns the result via the
// list_facts_since MCP tool.
func (s *FactStore) FactsSince(since time.Time, limit int, project string) ([]types.Fact, error) {
	return s.FactsSinceMatching(since, limit, project, nil)
}

// FactsSinceMatching is FactsSince restricted to facts whose metadata matches
// meta. The filter is applied before the limit, so a page holds up to limit
// matching facts and a cursor taken from its last timestamp pages through the
// matching set alone. A zero filter leaves the statement exactly as
// FactsSince's. Call meta.Validate first (see types.MetaFilter.SQL).
func (s *FactStore) FactsSinceMatching(since time.Time, limit int, project string, meta types.MetaFilter) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// Compare INSTANTS, not strings: the column holds RFC3339 with
	// mixed offsets ("…Z" from imports/seeds, "…-04:00" from live
	// writes), and lexicographic comparison across offsets silently
	// drops same-day facts (a scan cursor at 19:32Z excludes a fact
	// written at 15:32-04:00). julianday() normalizes both sides and,
	// unlike datetime(), keeps fractional seconds: datetime() truncates
	// to the second, so a cursor inside a second skipped every later
	// fact in it (see MembershipsSince for the same hazard).
	var conds []string
	var condArgs []any
	if project != "" {
		c, a := projectCondition(project)
		conds = append(conds, c)
		condArgs = append(condArgs, a...)
	}
	if !meta.IsZero() {
		c, a := meta.SQL("metadata")
		conds = append(conds, c)
		condArgs = append(condArgs, a...)
	}
	filter := ""
	for _, c := range conds {
		filter += ` AND ` + c
	}
	order := ` ORDER BY julianday(timestamp) ASC, rowid` // rowid: ties keep arrival order

	query := func(q string, args ...any) ([]types.Fact, error) {
		rows, err := s.db.Query(q, args...)
		if err != nil {
			return nil, fmt.Errorf("facts since: %w", err)
		}
		defer rows.Close()
		return scanFacts(rows)
	}

	q := `SELECT ` + factColumns + ` FROM facts WHERE julianday(timestamp) > julianday(?)` + filter + order
	args := append([]any{since.UTC().Format(time.RFC3339Nano)}, condArgs...)
	if limit <= 0 {
		return query(q, args...)
	}
	out, err := query(q+` LIMIT ?`, append(args, limit)...)
	if err != nil || len(out) < limit {
		return out, err
	}

	// Tie-safe pagination: callers cursor on the last fact's timestamp
	// with a strict > comparison, so facts sharing that timestamp beyond
	// the limit would be skipped forever. Extend the page with every
	// fact tying the boundary (at julianday precision, matching the
	// cursor comparison) that didn't fit, so a page can exceed limit.
	boundary := out[len(out)-1].Timestamp.UTC().Format(time.RFC3339Nano)
	tq := `SELECT ` + factColumns + ` FROM facts WHERE julianday(timestamp) = julianday(?)` + filter + order
	ties, err := query(tq, append([]any{boundary}, condArgs...)...)
	if err != nil {
		return out, err
	}
	seen := make(map[types.FactID]bool, len(out))
	for _, f := range out {
		seen[f.ID] = true
	}
	for _, f := range ties {
		if !seen[f.ID] {
			out = append(out, f)
		}
	}
	return out, nil
}

// LastReceived is the arrival cursor past every fact the store holds
// (see FactsReceivedAfter).
func (s *FactStore) LastReceived() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var top sql.NullInt64
	err := s.db.QueryRow(`SELECT MAX(rowid) FROM facts`).Scan(&top)
	return top.Int64, err
}

// FactsReceivedAfter returns facts this store received after seq (its
// insertion order, the facts rowid) or, when receivedSince is set, at or
// in a later second, oldest first, whose timestamp is at or after
// notBefore — a cursor by arrival rather than by fact time, so a fact
// that arrives late (queued offline, pushed later) is still seen.
// A row read for its receipt time sits at or below seq only when its
// rowid was reused; reReadAfter resumes those past a rowid, for a
// caller that stopped among them. seqs holds each returned fact's own
// place in the insertion order, for a caller that stops short of the
// last one. next is the cursor to resume from:
// past every row read, or, when fewer than limit matched, past every
// row in the store, so rows the notBefore floor skipped are not read
// again.
func (s *FactStore) FactsReceivedAfter(seq, reReadAfter int64, receivedSince, notBefore time.Time, limit int, project string) (facts []types.Fact, seqs []int64, next int64, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var top sql.NullInt64
	if err := s.db.QueryRow(`SELECT MAX(rowid) FROM facts`).Scan(&top); err != nil {
		return nil, nil, seq, fmt.Errorf("facts received after: %w", err)
	}
	query := `SELECT facts.rowid, ` + factColumns + ` FROM facts WHERE facts.rowid <= ? AND datetime(timestamp) >= datetime(?)`
	args := []any{top.Int64, notBefore.UTC().Format(time.RFC3339Nano)}
	if receivedSince.IsZero() {
		query += ` AND facts.rowid > ?`
		args = append(args, seq)
	} else {
		// created_at has whole seconds: from the second after
		// receivedSince (rows within its second have rowids past seq).
		query += ` AND (facts.rowid > ? OR (created_at > ? AND facts.rowid > ?))`
		args = append(args, seq, receivedSince.UTC().Format("2006-01-02 15:04:05"), reReadAfter)
	}
	if project != "" {
		cond, condArgs := projectCondition(project)
		query += ` AND ` + cond
		args = append(args, condArgs...)
	}
	query += ` ORDER BY facts.rowid ASC`
	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}
	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, nil, seq, fmt.Errorf("facts received after: %w", err)
	}
	defer rows.Close()
	next = seq
	for rows.Next() {
		var rowid int64
		f, err := scanFact(prefixScanner{rows, []any{&rowid}})
		if err != nil {
			return nil, nil, seq, err
		}
		facts = append(facts, *f)
		seqs = append(seqs, rowid)
		next = rowid
	}
	if err := rows.Err(); err != nil {
		return nil, nil, seq, err
	}
	if limit <= 0 || len(facts) < limit {
		next = max(next, top.Int64)
	}
	return facts, seqs, next, nil
}

// Len returns the number of facts.
func (s *FactStore) Len() (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return factCountOn(s.db)
}

func factCountOn(q querier) (int, error) {
	var count int
	err := q.QueryRow(`SELECT COUNT(*) FROM facts`).Scan(&count)
	return count, err
}

// AllIDs returns every fact ID (no content/metadata) in insertion order.
// Lightweight companion to All() for the full-scan retrieval path, which
// needs every ID to floor unmatched facts at a minimum score without paying
// to materialize full Fact rows.
func (s *FactStore) AllIDs() ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT id FROM facts`)
	if err != nil {
		return nil, fmt.Errorf("all ids: %w", err)
	}
	defer rows.Close()
	var ids []types.FactID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("all ids scan: %w", err)
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, rows.Err()
}

// AllTimestamps returns every fact's ID and timestamp without loading fact
// content — going through All() would materialize the whole corpus's
// content in memory just to discard it.
func (s *FactStore) AllTimestamps() ([]types.FactID, []time.Time, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(`SELECT id, timestamp FROM facts ORDER BY created_at, timestamp`)
	if err != nil {
		return nil, nil, fmt.Errorf("all timestamps: %w", err)
	}
	defer rows.Close()

	var ids []types.FactID
	var timestamps []time.Time
	for rows.Next() {
		var id, ts string
		if err := rows.Scan(&id, &ts); err != nil {
			return nil, nil, fmt.Errorf("all timestamps scan: %w", err)
		}
		parsed, err := parseTimestamp(ts)
		if err != nil {
			return nil, nil, fmt.Errorf("parse timestamp %q: %w", ts, err)
		}
		ids = append(ids, types.FactID(id))
		timestamps = append(timestamps, parsed)
	}
	return ids, timestamps, rows.Err()
}

// All returns all facts in insertion order.
func (s *FactStore) All() ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT ` + factColumns + ` FROM facts ORDER BY created_at, timestamp`,
	)
	if err != nil {
		return nil, fmt.Errorf("query all facts: %w", err)
	}
	defer rows.Close()

	return scanFacts(rows)
}

// AllReadable is All for a full upload: a row whose stored timestamp
// can't be parsed is left out and counted rather than failing the
// whole read, so one bad row doesn't keep every other fact from going
// up.
func (s *FactStore) AllReadable() (facts []types.Fact, unreadable int, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	rows, err := s.db.Query(
		`SELECT ` + factColumns + ` FROM facts ORDER BY created_at, timestamp`,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("query all facts: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		f, err := scanFact(rows)
		if errors.Is(err, errBadTimestamp) {
			unreadable++
			continue
		}
		if err != nil {
			return nil, unreadable, err
		}
		if f != nil {
			facts = append(facts, *f)
		}
	}
	return facts, unreadable, rows.Err()
}

// AllMatchingMeta returns the facts whose metadata matches m and not
// exclude (either may be empty), in the same order as All. It is All for a
// filtered read: with m set, the cost is the size of the matching set, not
// the store.
func (s *FactStore) AllMatchingMeta(m, exclude types.MetaFilter) ([]types.Fact, error) {
	if m.IsZero() && exclude.IsZero() {
		return s.All()
	}
	s.mu.RLock()
	defer s.mu.RUnlock()

	var conds []string
	var args []any
	if !m.IsZero() {
		cond, a := m.SQL("metadata")
		conds, args = append(conds, cond), append(args, a...)
	}
	if !exclude.IsZero() {
		cond, a := exclude.NotSQL("metadata")
		conds, args = append(conds, cond), append(args, a...)
	}
	rows, err := s.db.Query(
		`SELECT `+factColumns+` FROM facts WHERE `+strings.Join(conds, " AND ")+` ORDER BY created_at, timestamp`, args...,
	)
	if err != nil {
		return nil, fmt.Errorf("query facts matching metadata: %w", err)
	}
	defer rows.Close()

	return scanFacts(rows)
}

// AllByCaller returns facts filtered by caller_user and/or caller_agent.
// Empty strings are treated as "no filter" for that field.
func (s *FactStore) AllByCaller(callerUser, callerAgent string) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var conditions []string
	var args []any
	if callerUser != "" {
		conditions = append(conditions, "caller_user = ?")
		args = append(args, callerUser)
	}
	if callerAgent != "" {
		conditions = append(conditions, "caller_agent = ?")
		args = append(args, callerAgent)
	}

	query := `SELECT ` + factColumns + ` FROM facts`
	if len(conditions) > 0 {
		query += " WHERE " + joinStrings(conditions, " AND ")
	}
	query += " ORDER BY created_at, timestamp"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query facts by caller: %w", err)
	}
	defer rows.Close()

	return scanFacts(rows)
}

// FactFilter is a set of optional WHERE constraints for fact reads.
// Empty fields are no-ops; populated fields AND together. Designed for
// the unified-memory query path: a future Recall implementation routes
// the union of (project, scope, ownership, caller) filters through here.
type FactFilter struct {
	Project    string   // "" = no project filter; "default" = membership-less facts
	Projects   []string // overrides Project when non-empty (union of memberships)
	OwnerUser  string   // "" = no filter
	CallerUser string   // "" = no filter — distinct from OwnerUser on team server
}

// AllByFilter returns facts matching the constraint set, ordered chronologically.
// Pass FactFilter{} to get all facts (equivalent to All()).
//
// This is the workhorse for the unified-memory read path. Callers are expected
// to translate user-facing flags (--here, --mine, --shared, etc.) into a
// FactFilter and call this. The returned slice is independent of the underlying
// rowset; safe to retain.
func (s *FactStore) AllByFilter(f FactFilter) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var conditions []string
	var args []any

	if len(f.Projects) > 0 {
		cond, condArgs := projectsCondition(f.Projects)
		conditions = append(conditions, cond)
		args = append(args, condArgs...)
	} else if f.Project != "" {
		cond, condArgs := projectCondition(f.Project)
		conditions = append(conditions, cond)
		args = append(args, condArgs...)
	}
	if f.OwnerUser != "" {
		conditions = append(conditions, "owner_user = ?")
		args = append(args, f.OwnerUser)
	}
	if f.CallerUser != "" {
		conditions = append(conditions, "caller_user = ?")
		args = append(args, f.CallerUser)
	}

	query := `SELECT ` + factColumns + ` FROM facts`
	if len(conditions) > 0 {
		query += " WHERE " + joinStrings(conditions, " AND ")
	}
	query += " ORDER BY created_at, timestamp"

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, fmt.Errorf("query facts by filter: %w", err)
	}
	defer rows.Close()

	return scanFacts(rows)
}

// AllByProject is a convenience wrapper for the most common filter: a single
// project tag. Equivalent to AllByFilter(FactFilter{Project: name}).
func (s *FactStore) AllByProject(name string) ([]types.Fact, error) {
	return s.AllByFilter(FactFilter{Project: name})
}

// GetMany retrieves multiple facts by ID, preserving order.
func (s *FactStore) GetMany(ids []types.FactID) ([]types.Fact, error) {
	if len(ids) == 0 {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()
	return getManyOn(s.db, ids)
}

func getManyOn(q querier, ids []types.FactID) ([]types.Fact, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// Build a map for ordering
	factMap := make(map[types.FactID]types.Fact)

	// Query in batches to avoid SQLite variable limits
	batchSize := 500
	for i := 0; i < len(ids); i += batchSize {
		end := i + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[i:end]

		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for j, id := range batch {
			placeholders[j] = "?"
			args[j] = string(id)
		}

		query := fmt.Sprintf(
			`SELECT `+factColumns+` FROM facts WHERE id IN (%s)`,
			joinStrings(placeholders, ","),
		)
		rows, err := q.Query(query, args...)
		if err != nil {
			return nil, fmt.Errorf("query batch: %w", err)
		}
		facts, err := scanFacts(rows)
		rows.Close()
		if err != nil {
			return nil, err
		}
		for _, f := range facts {
			factMap[f.ID] = f
		}
	}

	// Return in requested order
	result := make([]types.Fact, 0, len(ids))
	for _, id := range ids {
		if f, ok := factMap[id]; ok {
			result = append(result, f)
		}
	}
	return result, nil
}

// Stats returns counts by source, leaving out share events. Pass
// project="" for the whole store; non-empty filters to facts tagged with
// that project.
func (s *FactStore) Stats(project string) (map[types.Source]int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	stats := make(map[types.Source]int)
	// Totals by source (index-only for the whole store), then the share
	// events among them taken off.
	for _, pass := range []struct {
		where string
		sign  int
	}{{"1", 1}, {isShareEvent, -1}} {
		q := `SELECT source, COUNT(*) FROM facts WHERE ` + pass.where
		args := []any{}
		if project != "" {
			cond, condArgs := projectCondition(project)
			q += ` AND ` + cond
			args = append(args, condArgs...)
		}
		q += ` GROUP BY source`
		if err := scanCounts(s.db, q, args, func(source string, n int) {
			stats[types.Source(source)] += pass.sign * n
		}); err != nil {
			return nil, err
		}
	}
	for src, n := range stats {
		if n <= 0 {
			delete(stats, src)
		}
	}
	return stats, nil
}

// scanCounts runs a (key, count) query, handing each row to add.
func scanCounts(db *sql.DB, q string, args []any, add func(string, int)) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		var n int
		if err := rows.Scan(&key, &n); err != nil {
			return err
		}
		add(key, n)
	}
	return rows.Err()
}

// UserStat holds per-user aggregate statistics.
type UserStat struct {
	CallerUser  string  `json:"caller_user"`
	CallerAgent string  `json:"caller_agent"`
	FactCount   int     `json:"fact_count"`
	AvgLength   float64 `json:"avg_length"`
	LastActive  string  `json:"last_active"`
	UserCount   int     `json:"user_count"`
	LLMCount    int     `json:"llm_count"`
	ToolCount   int     `json:"tool_count"`
}

// DayCount holds a date and its fact count.
type DayCount struct {
	Date  string `json:"date"`
	Count int    `json:"count"`
}

// DistinctCallers returns the list of distinct caller_user values. Pass
// project="" for the whole store; non-empty filters to that project.
func (s *FactStore) DistinctCallers(project string) ([]string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	q := `SELECT DISTINCT caller_user FROM facts WHERE caller_user != ''`
	args := []any{}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var callers []string
	for rows.Next() {
		var caller string
		if err := rows.Scan(&caller); err != nil {
			return nil, err
		}
		callers = append(callers, caller)
	}
	return callers, rows.Err()
}

// localCond matches locally-authored facts, and replicaCond everything
// else. The unified DB holds both: a shared-space sweep or a pull
// inserts other people's facts here, carrying their real owner_user and
// a ViaKey marker. Ownership backfills must never touch those, so the
// marker — local trust state that never travels — is the filter.
//
// Metadata that isn't JSON can't show whether the marker is there, so
// such a fact is neither local nor a replica for certain: backfills
// leave it alone, and OwnerCounts reports it apart (malformedCond,
// MalformedOwners), never as another account's. CASE evaluates in
// order, keeping the JSON functions off malformed text, which would
// otherwise fail the whole statement.
const (
	localCond = `CASE WHEN metadata IS NULL OR metadata = '' THEN 1
		WHEN NOT json_valid(metadata) THEN 0
		ELSE json_extract(metadata, '$.` + ViaKey + `') IS NULL END`
	replicaCond   = `NOT (` + localCond + `)`
	malformedCond = `(metadata IS NOT NULL AND metadata != '' AND NOT json_valid(metadata))`
)

// OwnerCounts tallies facts by owner_user across the whole store,
// separating locally-authored facts from replicas. Facts with malformed
// metadata are in neither (see MalformedOwners). owner_user is the
// CANONICAL account identity (see types.Fact) — the field authorization
// is checked against — as distinct from caller_user, which records who
// wrote the fact and is routinely device-qualified. Facts with an empty
// owner_user are reported under "".
//
// The split matters because only local facts are eligible for an
// ownership backfill: a replica's owner is a real other account.
func (s *FactStore) OwnerCounts() (local, replica map[string]int, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	local = make(map[string]int)
	replica = make(map[string]int)
	rows, err := s.db.Query(`SELECT owner_user, ` + replicaCond + `, COUNT(*) FROM facts WHERE NOT ` + malformedCond + ` GROUP BY owner_user, ` + replicaCond)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()

	for rows.Next() {
		var owner string
		var isReplica bool
		var n int
		if err := rows.Scan(&owner, &isReplica, &n); err != nil {
			return nil, nil, err
		}
		if isReplica {
			replica[owner] += n
		} else {
			local[owner] += n
		}
	}
	return local, replica, rows.Err()
}

// MalformedOwners counts, by owner_user, the facts whose metadata isn't
// JSON. OwnerCounts leaves them out: whether one is this machine's own
// or a replica can't be read, so a backfill never renames it, and it
// is reported as neither.
func (s *FactStore) MalformedOwners() (map[string]int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]int)
	rows, err := s.db.Query(`SELECT owner_user, COUNT(*) FROM facts WHERE ` + malformedCond + ` GROUP BY owner_user`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var owner string
		var n int
		if err := rows.Scan(&owner, &n); err != nil {
			return nil, err
		}
		out[owner] = n
	}
	return out, rows.Err()
}

// MalformedIDs lists the IDs of owner's facts whose metadata can't be
// read (MalformedOwners counts them).
func (s *FactStore) MalformedIDs(owner string) ([]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT id FROM facts WHERE `+malformedCond+` AND owner_user = ? ORDER BY created_at`, owner)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []types.FactID
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, types.FactID(id))
	}
	return ids, rows.Err()
}

// OwnSpan counts this machine's own memories, and the span of their
// timestamps, reading only the columns that decide it, never fact
// content. It is sync.UploadableFact in SQL: no via marker, not a share
// event, and owned by account, by the author stamp, or by no one.
func (s *FactStore) OwnSpan(account, stamp string) (n int, first, last time.Time, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	// A via marker or share-event kind counts only where scanFact would
	// read it: metadata that is valid JSON, an object, and holds nothing
	// but strings (or nulls). Anything else fails to decode into
	// map[string]string, so scanFact drops the whole of it and
	// UploadableFact sees neither. CASE evaluates in order, keeping the
	// JSON functions off malformed text.
	rows, err := s.db.Query(`SELECT timestamp FROM facts
		WHERE CASE
			WHEN NOT json_valid(metadata) THEN 0
			WHEN json_type(metadata) != 'object' THEN 0
			WHEN EXISTS (SELECT 1 FROM json_each(facts.metadata) WHERE type NOT IN ('text', 'null')) THEN 0
			WHEN json_type(metadata, '$.`+ViaKey+`') = 'text' AND json_extract(metadata, '$.`+ViaKey+`') != '' THEN 1
			WHEN json_type(metadata, '$.kind') = 'text' AND json_extract(metadata, '$.kind') = 'share-event' THEN 1
			ELSE 0 END = 0
		AND owner_user IN ('', ?, ?)`, account, stamp)
	if err != nil {
		return 0, first, last, fmt.Errorf("own span: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return 0, first, last, fmt.Errorf("own span: %w", err)
		}
		t, err := parseTimestamp(raw)
		if err != nil {
			return 0, first, last, fmt.Errorf("own span: parse timestamp %q: %w", raw, err)
		}
		n++
		if first.IsZero() || t.Before(first) {
			first = t
		}
		if t.After(last) {
			last = t
		}
	}
	return n, first, last, rows.Err()
}

// RenameOwner repoints owner_user from one identity to another on
// LOCALLY-AUTHORED facts, leaving caller_user (authorship) untouched.
// This is the backfill for a store written before the account identity
// was known — locally owner_user defaults to the device-qualified author
// stamp, which the team server will not authorize a share against.
// Returns the number of rows changed.
//
// Replicas are excluded, not incidentally but as the point: a teammate's
// swept fact carries their real account in owner_user, and rewriting it
// would make their content read as locally owned — mixing it into
// --mine and destroying the very distinction owner_user exists to draw.
//
// A fact whose metadata isn't JSON can't be told apart from a replica,
// so it is left as it is and counted in skipped, rather than failing
// the rename for every other fact.
//
// from="" matches facts with no owner recorded at all.
func (s *FactStore) RenameOwner(from, to string) (renamed, skipped int, err error) {
	if to == "" {
		return 0, 0, fmt.Errorf("rename owner: target identity must not be empty")
	}
	if from == to {
		return 0, 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	result, err := s.db.Exec(`UPDATE facts SET owner_user = ? WHERE owner_user = ? AND `+localCond, to, from)
	if err != nil {
		return 0, 0, fmt.Errorf("rename owner: %w", err)
	}
	rows, _ := result.RowsAffected()
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM facts WHERE owner_user = ? AND `+malformedCond, from).Scan(&skipped); err != nil {
		return int(rows), 0, fmt.Errorf("rename owner: count skipped: %w", err)
	}
	return int(rows), skipped, nil
}

// SetCallerAgent relabels fact id with the agent that captured it, in the
// caller_agent column and its metadata, when the label differs. A sync
// replay uses it to repair facts an earlier push left under the pushing
// key's agent. Reports whether the fact changed.
func (s *FactStore) SetCallerAgent(id types.FactID, agent string) (bool, error) {
	if agent == "" {
		return false, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return setCallerAgentOn(s.db, id, agent)
}

func setCallerAgentOn(q querier, id types.FactID, agent string) (bool, error) {
	if agent == "" {
		return false, nil
	}
	result, err := q.Exec(`UPDATE facts SET caller_agent = ?1,
		metadata = CASE WHEN json_valid(metadata) THEN json_set(metadata, '$.caller_agent', ?1)
			ELSE json_object('caller_agent', ?1) END
		WHERE id = ?2 AND caller_agent IS NOT ?1`, agent, string(id))
	if err != nil {
		return false, fmt.Errorf("set caller agent: %w", err)
	}
	rows, _ := result.RowsAffected()
	return rows > 0, nil
}

// FactsByDay returns daily fact counts for the last N days, leaving out
// share events, optionally scoped to a project. Pass project="" for the
// whole store.
func (s *FactStore) FactsByDay(days int, project string) ([]DayCount, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	byDay := make(map[string]int)
	// Daily totals, then the share events among them taken off.
	for _, pass := range []struct {
		where string
		sign  int
	}{{"1", 1}, {isShareEvent, -1}} {
		q := `SELECT date(timestamp) as d, COUNT(*) as c FROM facts
			WHERE date(timestamp) >= ? AND ` + pass.where
		args := []any{since}
		if project != "" {
			cond, condArgs := projectCondition(project)
			q += ` AND ` + cond
			args = append(args, condArgs...)
		}
		q += ` GROUP BY d`
		if err := scanCounts(s.db, q, args, func(day string, n int) {
			byDay[day] += pass.sign * n
		}); err != nil {
			return nil, err
		}
	}
	var counts []DayCount
	for day, n := range byDay {
		if n > 0 {
			counts = append(counts, DayCount{Date: day, Count: n})
		}
	}
	sort.Slice(counts, func(i, j int) bool { return counts[i].Date < counts[j].Date })
	return counts, nil
}

// UserStats returns aggregate statistics per (caller_user, caller_agent)
// pair — one row per distinct client, not one per user. Grouping by user
// alone forced a single agent label onto every user, and picking it with
// MAX(caller_agent) surfaced the alphabetically-last agent regardless of
// its volume or recency (e.g. a user with 10k claude-code facts and 10
// stale opencode facts was labeled "opencode"). Per-client rows keep each
// agent's count and last-active honest. Pass project="" for the whole
// store; non-empty filters to facts tagged with that project.
func (s *FactStore) UserStats(project string) ([]UserStat, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	q := `
		SELECT
			CASE WHEN caller_user != '' THEN caller_user ELSE '(unknown)' END as cu,
			CASE WHEN caller_agent != '' THEN caller_agent ELSE '(unknown)' END as ca,
			COUNT(*) as cnt,
			AVG(LENGTH(content)) as avg_len,
			MAX(timestamp) as last_ts,
			SUM(CASE WHEN source = 'user' THEN 1 ELSE 0 END) as user_cnt,
			SUM(CASE WHEN source = 'llm' THEN 1 ELSE 0 END) as llm_cnt,
			SUM(CASE WHEN source = 'tool' THEN 1 ELSE 0 END) as tool_cnt
		FROM facts`
	args := []any{}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` WHERE ` + cond
		args = append(args, condArgs...)
	}
	q += ` GROUP BY cu, ca ORDER BY cnt DESC`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var stats []UserStat
	for rows.Next() {
		var us UserStat
		if err := rows.Scan(&us.CallerUser, &us.CallerAgent, &us.FactCount, &us.AvgLength, &us.LastActive, &us.UserCount, &us.LLMCount, &us.ToolCount); err != nil {
			return nil, err
		}
		stats = append(stats, us)
	}
	return stats, rows.Err()
}

// RecentFacts returns the most recent N facts ordered by timestamp
// descending, leaving out share events. Pass project="" for the whole
// store; non-empty filters to facts tagged with that project.
func (s *FactStore) RecentFacts(limit int, project string) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	q := `SELECT ` + factColumns + ` FROM facts WHERE ` + notShareEvent
	args := []any{}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}
	q += ` ORDER BY timestamp DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}

// LatestWindow narrows LatestFacts. The zero value is the whole store.
type LatestWindow struct {
	// Since and Before bound the fact's time: at or after Since, before
	// Before. Zero is no bound.
	Since, Before time.Time
	// Projects keeps the facts in any of these projects ("default" is
	// the membership-less ones). None is every project.
	Projects []string
}

// LatestFacts returns the newest limit facts in w, newest first.
func (s *FactStore) LatestFacts(limit int, w LatestWindow) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	q := `SELECT ` + factColumns + ` FROM facts WHERE ` + notShareEvent
	args := []any{}
	// datetime() on both sides, as in AllBefore: the column holds mixed
	// offsets.
	if !w.Since.IsZero() {
		q += ` AND datetime(timestamp) >= datetime(?)`
		args = append(args, w.Since.UTC().Format(time.RFC3339Nano))
	}
	if !w.Before.IsZero() {
		q += ` AND datetime(timestamp) < datetime(?)`
		args = append(args, w.Before.UTC().Format(time.RFC3339Nano))
	}
	if len(w.Projects) > 0 {
		cond, condArgs := projectsCondition(w.Projects)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}
	q += ` ORDER BY timestamp DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}

// HourCount holds an hour-of-day, day-of-week, and fact count.
type HourCount struct {
	Hour      int `json:"hour"`
	DayOfWeek int `json:"dow"` // 0=Sunday, 1=Monday, ..., 6=Saturday
	Count     int `json:"count"`
}

// FactsByHour returns fact counts grouped by hour and day-of-week for
// the last N days, optionally scoped to a project.
func (s *FactStore) FactsByHour(days int, project string) ([]HourCount, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	q := `
		SELECT CAST(strftime('%H', timestamp) AS INTEGER) as hour,
		       CAST(strftime('%w', timestamp) AS INTEGER) as dow,
		       COUNT(*) as c
		FROM facts
		WHERE date(timestamp) >= ?`
	args := []any{since}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}
	q += ` GROUP BY hour, dow`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var counts []HourCount
	for rows.Next() {
		var hc HourCount
		if err := rows.Scan(&hc.Hour, &hc.DayOfWeek, &hc.Count); err != nil {
			return nil, err
		}
		counts = append(counts, hc)
	}
	return counts, rows.Err()
}

// DaySourceCount holds a date, source type, and fact count.
type DaySourceCount struct {
	Date   string `json:"date"`
	Source string `json:"source"`
	Count  int    `json:"count"`
}

// FactsByDayAndSource returns fact counts per day per source for the
// last N days, optionally scoped to a project.
func (s *FactStore) FactsByDayAndSource(days int, project string) ([]DaySourceCount, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	q := `
		SELECT date(timestamp) as d, source, COUNT(*) as c
		FROM facts
		WHERE date(timestamp) >= ?`
	args := []any{since}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}
	q += ` GROUP BY d, source ORDER BY d`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var counts []DaySourceCount
	for rows.Next() {
		var dsc DaySourceCount
		if err := rows.Scan(&dsc.Date, &dsc.Source, &dsc.Count); err != nil {
			return nil, err
		}
		counts = append(counts, dsc)
	}
	return counts, rows.Err()
}

// FactsBySourceSince returns facts for a given source within the last N
// days, optionally scoped to a project.
func (s *FactStore) FactsBySourceSince(days int, source types.Source, project string) ([]types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	q := `SELECT ` + factColumns + ` FROM facts
		 WHERE source = ? AND date(timestamp) >= ?`
	args := []any{string(source), since}
	if project != "" {
		cond, condArgs := projectCondition(project)
		q += ` AND ` + cond
		args = append(args, condArgs...)
	}
	q += ` ORDER BY timestamp DESC`

	rows, err := s.db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanFacts(rows)
}

// Close closes the underlying database.
func (s *FactStore) Close() error {
	// Checkpoint WAL to ensure all writes are flushed to the main database
	// before closing. Without this, short-lived processes (CLI commands)
	// may lose writes that are still in the WAL.
	s.vecMu.Lock()
	if s.closing == nil {
		s.closing = make(chan struct{})
	}
	select {
	case <-s.closing:
	default:
		close(s.closing)
	}
	s.vecMu.Unlock()
	s.bg.Wait()
	s.db.Exec("PRAGMA wal_checkpoint(PASSIVE)")
	return s.db.Close()
}

// DataVersion returns SQLite's PRAGMA data_version for the underlying
// connection. The pragma is incremented atomically by SQLite whenever
// the database file is modified by ANY other database connection — same
// process or different — making it the natural invalidation signal for
// a long-lived in-memory cache that wants to know when the on-disk DB
// has drifted out from under it.
//
// Key behavior worth remembering: writes made through THIS connection do
// NOT increment the value returned here. Cross-connection writes do.
// Callers using this for cache invalidation must therefore mark the
// cache dirty after their own writes; the pragma only catches writes
// they didn't make themselves.
//
// See https://www.sqlite.org/pragma.html#pragma_data_version
func (s *FactStore) DataVersion() (int64, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var v int64
	if err := s.db.QueryRow(`PRAGMA data_version`).Scan(&v); err != nil {
		return 0, fmt.Errorf("read data_version: %w", err)
	}
	return v, nil
}

// Path returns the store directory path.
func (s *FactStore) Path() string {
	return s.path
}

// scanner is implemented by both *sql.Row and *sql.Rows
type scanner interface {
	Scan(dest ...any) error
}

// prefixScanner scans leading columns into prefix before a fact's.
type prefixScanner struct {
	row    scanner
	prefix []any
}

func (p prefixScanner) Scan(dest ...any) error {
	return p.row.Scan(append(append([]any{}, p.prefix...), dest...)...)
}

// errBadTimestamp marks a row whose stored timestamp can't be parsed.
var errBadTimestamp = errors.New("parse timestamp")

func scanFact(row scanner) (*types.Fact, error) {
	var (
		id          string
		content     string
		source      string
		timestamp   string
		metaJSON    sql.NullString
		callerUser  string
		callerAgent string
		project     string
		ownerUser   string
		remoteID    string
		dedupKey    sql.NullString
	)

	if err := row.Scan(&id, &content, &source, &timestamp, &metaJSON, &callerUser, &callerAgent,
		&project, &ownerUser, &remoteID, &dedupKey); err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, fmt.Errorf("scan fact: %w", err)
	}

	ts, err := parseTimestamp(timestamp)
	if err != nil {
		return nil, fmt.Errorf("%w %q: %w", errBadTimestamp, timestamp, err)
	}

	fact := &types.Fact{
		ID:          types.FactID(id),
		Content:     content,
		Source:      types.Source(source),
		Timestamp:   ts,
		CallerUser:  callerUser,
		CallerAgent: callerAgent,
		Metadata:    make(map[string]string),
		Project:     project,
		OwnerUser:   ownerUser,
		RemoteID:    remoteID,
		DedupKey:    dedupKey.String,
	}

	if metaJSON.Valid && metaJSON.String != "" {
		if err := json.Unmarshal([]byte(metaJSON.String), &fact.Metadata); err != nil {
			// Non-fatal: metadata might be malformed
			fact.Metadata = make(map[string]string)
		}
	}

	return fact, nil
}

func scanFacts(rows *sql.Rows) ([]types.Fact, error) {
	var facts []types.Fact
	for rows.Next() {
		f, err := scanFact(rows)
		if err != nil {
			return nil, err
		}
		if f != nil {
			facts = append(facts, *f)
		}
	}
	return facts, rows.Err()
}

func parseTimestamp(s string) (time.Time, error) {
	// Try RFC3339Nano first (Go native)
	if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
		return t, nil
	}
	// Try RFC3339
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	// Try Python's naive ISO format (no timezone)
	if t, err := time.Parse("2006-01-02T15:04:05.999999", s); err == nil {
		return t, nil
	}
	if t, err := time.Parse("2006-01-02T15:04:05", s); err == nil {
		return t, nil
	}
	// SQLite's datetime() format: space separator, no zone. SQLite reads
	// it as UTC (so fact_times does), and time.Parse does the same.
	if t, err := time.Parse("2006-01-02 15:04:05.999999999", s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("unsupported timestamp format: %s", s)
}

func nullableString(b []byte) sql.NullString {
	if len(b) == 0 {
		return sql.NullString{}
	}
	return sql.NullString{String: string(b), Valid: true}
}

// --- Activity log ---

// LogActivity records a timestamped event in the activity log with an
// empty status. Preserved for back-compat with callers that don't
// (yet) track outcomes — new instrumentation should use
// LogActivityWithStatus.
func (s *FactStore) LogActivity(eventType, callerUser, callerAgent string) error {
	return s.LogActivityWithStatus(eventType, "", callerUser, callerAgent)
}

// LogActivityWithStatus records a timestamped event with an outcome
// tag. Status values are open-ended strings; conventional values used
// by shmem itself include:
//
//	succeeded        — the operation completed and returned a useful result
//	no_facts         — DB had no facts to consult (typically: early run, fresh project)
//	llm_unavailable  — LLM provider misconfigured or unreachable
//	failed           — generic failure (retry exhausted, validation error post-DB-open)
//	(empty)          — outcome unknown / pre-instrumentation row
//
// The empty default exists so historical rows (logged via LogActivity
// before the status column existed) read sensibly: pre-fix logs were
// only written on success, so ” should be interpreted as "succeeded"
// when computing historical adoption rates. Going forward, every
// shmem call site populates status explicitly.
func (s *FactStore) LogActivityWithStatus(eventType, status, callerUser, callerAgent string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if !s.activityTsMs {
		_, err := s.db.Exec(
			`INSERT INTO activity_log (event_type, status, caller_user, caller_agent) VALUES (?, ?, ?, ?)`,
			eventType, status, callerUser, callerAgent,
		)
		return err
	}
	ts, tsMs := logNow()
	_, err := s.db.Exec(
		`INSERT INTO activity_log (timestamp, ts_ms, event_type, status, caller_user, caller_agent) VALUES (?, ?, ?, ?, ?, ?)`,
		ts, tsMs, eventType, status, callerUser, callerAgent,
	)
	return err
}

// --- Retrievals telemetry ---

// LogRetrieval records that a single fact was surfaced to a caller.
// eventType is the read surface that produced the row — conventional
// values used by shmem itself: "recall" (MCP recall_memory and CLI
// shmem-query), "ask" (MCP ask_memory and CLI shmem-ask). queryString
// is the raw user input (question or search terms) and may be empty
// if the caller didn't pass one. callerUser / callerAgent identify
// the requester. For bulk writes (e.g. one row per fact in a recall
// result set) prefer LogRetrievals, which amortizes the per-fact
// insert in a single transaction.
func (s *FactStore) LogRetrieval(eventType, factID, queryString, callerUser, callerAgent string) error {
	return s.LogRetrievals(eventType, []string{factID}, queryString, callerUser, callerAgent)
}

// LogRetrievals records a batch of fact retrievals from a single
// read call. Writes one row per fact in a single transaction. No-op
// when factIDs is empty — saves a write when a query returned
// nothing, and keeps the read path's defer call safe to invoke
// unconditionally. eventType / queryString / callerUser /
// callerAgent are the same for every row in the batch.
func (s *FactStore) LogRetrievals(eventType string, factIDs []string, queryString, callerUser, callerAgent string) error {
	if len(factIDs) == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	// With ts_ms, every row of the batch carries the same clock reading,
	// which is when the read happened.
	query := `INSERT INTO retrievals (fact_id, query_string, event_type, caller_user, caller_agent) VALUES (?, ?, ?, ?, ?)`
	var extra []any
	if s.retrievalsTsMs {
		query = `INSERT INTO retrievals (fact_id, query_string, event_type, caller_user, caller_agent, timestamp, ts_ms) VALUES (?, ?, ?, ?, ?, ?, ?)`
		ts, tsMs := logNow()
		extra = []any{ts, tsMs}
	}

	// queryString is nullable: store SQL NULL when blank so the
	// "no query passed" case is distinguishable from "user typed an
	// empty string" at analysis time.
	var qArg any
	if queryString != "" {
		qArg = queryString
	}

	// Write lock first, as for every store write (see withImmediateTx).
	err := withImmediateTx(s.db, func(c *sql.Conn) error {
		ctx := context.Background()
		stmt, err := c.PrepareContext(ctx, query)
		if err != nil {
			return fmt.Errorf("prepare retrievals insert: %w", err)
		}
		defer stmt.Close()
		for _, factID := range factIDs {
			if _, err := stmt.ExecContext(ctx, append([]any{factID, qArg, eventType, callerUser, callerAgent}, extra...)...); err != nil {
				return fmt.Errorf("insert retrieval row: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("log retrievals: %w", err)
	}
	return nil
}

// WeeklyActivity holds the activity count for a calendar week.
type WeeklyActivity struct {
	Week        string `json:"week"` // ISO week start date (Monday), e.g. "2026-03-30"
	Recalls     int    `json:"recalls"`
	Inserts     int    `json:"inserts"`
	AskMemory   int    `json:"ask_memory"`
	UniqueUsers int    `json:"unique_users"`
}

// ActivityWindow holds activity totals over a rolling window of days.
type ActivityWindow struct {
	Days        int `json:"days"`
	Recalls     int `json:"recalls"`
	Inserts     int `json:"inserts"`
	AskMemory   int `json:"ask_memory"`
	UniqueUsers int `json:"unique_users"`
}

// ActivitySince returns activity totals over the trailing `days` days.
//
// WAW buckets by calendar week, which is the wrong shape for a rolling
// "last N days" figure: a 7-day window almost always straddles two week
// buckets, so no single bucket answers the question. Summing the buckets
// would fix the event counts but not UniqueUsers, where a caller active
// in both weeks gets counted twice. One aggregate over the whole window
// gets both right.
func (s *FactStore) ActivitySince(days int) (ActivityWindow, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	w := ActivityWindow{Days: days}
	since := time.Now().UTC().AddDate(0, 0, -days).Format("2006-01-02")
	err := s.db.QueryRow(`
		SELECT
			COALESCE(SUM(CASE WHEN event_type = 'recall' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN event_type = 'insert' THEN 1 ELSE 0 END), 0),
			COALESCE(SUM(CASE WHEN event_type = 'ask' THEN 1 ELSE 0 END), 0),
			COUNT(DISTINCT CASE WHEN caller_user != '' THEN caller_user END)
		FROM activity_log
		WHERE date(timestamp) >= ?
	`, since).Scan(&w.Recalls, &w.Inserts, &w.AskMemory, &w.UniqueUsers)
	return w, err
}

// WAW returns Weekly Active Workflow metrics for the last N weeks.
// A "workflow" is a week with at least one recall or ask_memory event.
func (s *FactStore) WAW(weeks int) ([]WeeklyActivity, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -weeks*7).Format("2006-01-02")
	rows, err := s.db.Query(`
		SELECT
			date(timestamp, 'weekday 0', '-6 days') as week_start,
			SUM(CASE WHEN event_type = 'recall' THEN 1 ELSE 0 END) as recalls,
			SUM(CASE WHEN event_type = 'insert' THEN 1 ELSE 0 END) as inserts,
			SUM(CASE WHEN event_type = 'ask' THEN 1 ELSE 0 END) as asks,
			COUNT(DISTINCT CASE WHEN caller_user != '' THEN caller_user END) as unique_users
		FROM activity_log
		WHERE date(timestamp) >= ?
		GROUP BY week_start
		ORDER BY week_start
	`, since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var result []WeeklyActivity
	for rows.Next() {
		var w WeeklyActivity
		if err := rows.Scan(&w.Week, &w.Recalls, &w.Inserts, &w.AskMemory, &w.UniqueUsers); err != nil {
			return nil, err
		}
		result = append(result, w)
	}
	return result, rows.Err()
}

// ActiveWeeks returns the number of weeks with at least one recall or ask event
// in the last N weeks. This is the WAW (Weekly Active Workflows) metric.
func (s *FactStore) ActiveWeeks(weeks int) (int, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	since := time.Now().UTC().AddDate(0, 0, -weeks*7).Format("2006-01-02")
	var count int
	err := s.db.QueryRow(`
		SELECT COUNT(DISTINCT date(timestamp, 'weekday 0', '-6 days'))
		FROM activity_log
		WHERE date(timestamp) >= ?
		  AND event_type IN ('recall', 'ask')
	`, since).Scan(&count)
	return count, err
}

func joinStrings(strs []string, sep string) string {
	if len(strs) == 0 {
		return ""
	}
	result := strs[0]
	for _, s := range strs[1:] {
		result += sep + s
	}
	return result
}

// LatestTurnInSession returns the most recently inserted user or llm fact
// in project whose metadata carries session_id = sessionID, or nil if there
// is none. Rows made by the sharing pipeline (stand-ins, narration, edited
// copies and distillations, which take their sources' session_id and carry
// redacted_by or distilled_from) are not turns of the session and are
// skipped. Only the last lookback inserted rows are searched, newest
// first, so the cost stays flat as the store grows: the caller wants a fact
// written moments ago.
func (s *FactStore) LatestTurnInSession(sessionID, project string, lookback int) (*types.Fact, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	projCond, projArgs := projectCondition(project)
	args := append([]any{lookback, string(types.SourceUser), string(types.SourceLLM), sessionID}, projArgs...)
	rows, err := s.db.Query(`SELECT `+factColumns+` FROM facts
		WHERE rowid > (SELECT COALESCE(MAX(rowid), 0) FROM facts) - ?
		  AND source IN (?, ?)
		  AND json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$.session_id') = ?
		  AND json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$.redacted_by') IS NULL
		  AND json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$.distilled_from') IS NULL
		  AND `+projCond+`
		ORDER BY rowid DESC LIMIT 1`, args...)
	if err != nil {
		return nil, fmt.Errorf("latest turn in session: %w", err)
	}
	defer rows.Close()
	facts, err := scanFacts(rows)
	if err != nil || len(facts) == 0 {
		return nil, err
	}
	return &facts[0], nil
}

// ImportKeys returns the import_key metadata values that start with
// prefix, each with the id of the fact carrying it. A keyed importer that
// runs often (a capture job) seeds its dedup set from these alone instead
// of loading every fact's content.
func (s *FactStore) ImportKeys(prefix string) (map[string]types.FactID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rows, err := s.db.Query(`SELECT k, id FROM (
		SELECT id, json_extract(CASE WHEN json_valid(metadata) THEN metadata END, '$.import_key') AS k FROM facts
	) WHERE k IS NOT NULL AND substr(k, 1, length(?)) = ?`, prefix, prefix)
	if err != nil {
		return nil, fmt.Errorf("import keys: %w", err)
	}
	defer rows.Close()
	keys := map[string]types.FactID{}
	for rows.Next() {
		var k, id string
		if err := rows.Scan(&k, &id); err != nil {
			return nil, fmt.Errorf("import keys: %w", err)
		}
		keys[k] = types.FactID(id)
	}
	return keys, rows.Err()
}
