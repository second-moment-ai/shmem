// Package pending is the offline write buffer for hosted-mode shmem.
// Facts get queued on every local write and drained to the remote on
// success. Failed drains keep the entry with retry_count + last_error;
// the next drain pass retries. It is the push_queue table of the
// machine's local database, ~/.shmem/local.db (older releases kept it in
// ~/.shmem/pending/queue.db; see OpenAt).
// Issue #113.
package pending

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/sqlitedrv"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Queue is a persistent FIFO of facts waiting to be pushed to a remote.
// Safe for concurrent use.
type Queue struct {
	db   *sql.DB
	path string
	mu   sync.Mutex
}

// LocalDBFile is the machine's own database: state that belongs to this
// machine and never syncs. The push queue is its first table.
const LocalDBFile = "local.db"

// CurrentSchemaVersion is the on-disk schema this binary writes to
// local.db, stamped via PRAGMA user_version. Open refuses a database
// stamped higher — it was written by a newer shmem, so running our own
// schema against a shape we don't understand could corrupt it.
//
// Bump this ONLY when a release changes the schema in a way an older
// binary cannot safely operate on (a dropped/renamed column, a new table
// older code's DDL would fight). A plain IF-NOT-EXISTS addition an older
// binary ignores does not warrant a bump. A bump is a one-way gate: once a
// database is stamped vN, no shmem older than vN opens it.
//
// It matters more here than "internal scratch state" suggests: the queue
// holds local writes that have NOT yet reached the remote, so an older
// binary silently misreading a newer queue drops pushes rather than
// costing a re-sync.
const CurrentSchemaVersion = 1

// legacySchemaVersion is the newest schema of pending/queue.db, the file
// the queue had to itself before local.db.
const legacySchemaVersion = 1

// OpenAt creates or attaches to the push queue of the account at loc: the
// push_queue table of <root>/local.db. Writes an older release left in
// pending/queue.db are brought in on the first open, in the order they
// were queued.
func OpenAt(loc storeloc.Location) (*Queue, error) {
	if loc.Root == "" {
		return nil, fmt.Errorf("pending: no shmem root")
	}
	// A reverted account's queue is pending/queue.db again, the older
	// release's; refuse before creating a local.db beside it.
	if err := store.RefuseReverted(filepath.Dir(loc.StoreFile())); err != nil {
		return nil, fmt.Errorf("pending: %w", err)
	}
	q, err := Open(loc.Root)
	if err != nil {
		return nil, err
	}
	if err := accountdb.Import(q.db, loc, accountdb.Legacy{
		Name:       "pending/queue.db",
		Path:       filepath.Join(loc.QueueDir(), "queue.db"),
		MaxVersion: legacySchemaVersion,
		Copy: func(ctx context.Context, c *sql.Conn, _ int) error {
			_, err := c.ExecContext(ctx, `INSERT OR IGNORE INTO main.push_queue
				(dedup_key, content, source, timestamp, metadata, project, retry_count, last_error, queued_at)
				SELECT dedup_key, content, source, timestamp, metadata, project, retry_count, last_error, queued_at
				FROM legacy.queue ORDER BY id`)
			return err
		},
	}); err != nil {
		_ = q.Close()
		return nil, fmt.Errorf("pending: %w", err)
	}
	return q, nil
}

// Exists reports whether the account at loc has a queue (or one an older
// release left), so a read-only caller can skip opening, and so creating,
// one.
func Exists(loc storeloc.Location) bool {
	if _, err := os.Stat(filepath.Join(loc.Root, LocalDBFile)); err == nil {
		return true
	}
	_, err := os.Stat(filepath.Join(loc.QueueDir(), "queue.db"))
	return err == nil
}

// Open creates or attaches to the queue in dir/local.db (0700 perms). It
// imports nothing; OpenAt is the one that knows an account's older files.
func Open(dir string) (*Queue, error) {
	if err := mkdirIfNeeded(dir); err != nil {
		return nil, fmt.Errorf("pending: create dir: %w", err)
	}
	path := filepath.Join(dir, LocalDBFile)
	// WAL plus a busy timeout, as the other stores open: several
	// processes (hooks, the CLI, a local shmem-mcp's background drain)
	// open this queue at once, and without a timeout an overlapping
	// open fails immediately with SQLITE_BUSY. Set per connection in
	// the DSN because database/sql pools connections.
	db, err := sql.Open("sqlite", path+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)&_pragma=synchronous(NORMAL)")
	if err != nil {
		return nil, fmt.Errorf("pending: open sqlite: %w", err)
	}

	// Schema-version guard, mirroring the other stores. A fresh database
	// reads 0, which is never newer, and stamps up below.
	var onDisk int
	if err := db.QueryRow("PRAGMA user_version").Scan(&onDisk); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pending: read schema version: %w", err)
	}
	// The first query opened the database in WAL mode, creating its
	// files under the umask; it holds memory content, so keep it private.
	sqlitedrv.RestrictFileModes(path)
	if onDisk > CurrentSchemaVersion {
		_ = db.Close()
		return nil, fmt.Errorf(
			"local database at %s was created by a newer version of shmem "+
				"(on-disk schema v%d, this binary understands v%d) — "+
				"upgrade shmem to open it: shmem upgrade",
			path, onDisk, CurrentSchemaVersion)
	}

	if _, err := db.Exec(queueSchema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("pending: create schema: %w", err)
	}

	// Stamp only when it changed: PRAGMA user_version = N is a real write, so
	// a database already at the current version is left untouched.
	if onDisk != CurrentSchemaVersion {
		if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion)); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("pending: stamp schema version: %w", err)
		}
	}
	return &Queue{db: db, path: path}, nil
}

const queueSchema = `
	CREATE TABLE IF NOT EXISTS push_queue (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		dedup_key   TEXT NOT NULL UNIQUE,
		content     TEXT NOT NULL,
		source      TEXT NOT NULL,
		timestamp   TEXT NOT NULL,
		metadata    TEXT NOT NULL DEFAULT '',
		project     TEXT NOT NULL DEFAULT '',
		retry_count INTEGER NOT NULL DEFAULT 0,
		last_error  TEXT NOT NULL DEFAULT '',
		queued_at   TEXT NOT NULL DEFAULT (datetime('now'))
	);
	CREATE INDEX IF NOT EXISTS idx_push_queue_queued_at ON push_queue(queued_at);
`

// Revert writes the queue of the account at loc back to
// pending/queue.db, the file releases before local.db read, and removes
// local.db, which holds nothing else. It reports whether there was a
// queue to write.
func Revert(loc storeloc.Location) (bool, error) {
	path := filepath.Join(loc.Root, LocalDBFile)
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)")
	if err != nil {
		return false, fmt.Errorf("pending: %w", err)
	}
	const cols = "dedup_key, content, source, timestamp, metadata, project, retry_count, last_error, queued_at"
	did, err := accountdb.Revert(db, accountdb.Export{
		Name:    "pending/queue.db",
		Path:    filepath.Join(loc.QueueDir(), "queue.db"),
		Version: legacySchemaVersion,
		// The older file's table is the same one under its older name.
		Schema: strings.ReplaceAll(queueSchema, "push_queue", "queue"),
		Table:  "push_queue",
		Copy: func(ctx context.Context, c *sql.Conn) error {
			_, err := c.ExecContext(ctx, `INSERT INTO legacy.queue (`+cols+`) SELECT `+cols+` FROM main.push_queue ORDER BY id`)
			return err
		},
	})
	if err == nil {
		// Fold the write-ahead log in so removing the file leaves no
		// stray -wal behind.
		_, _ = db.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`)
	}
	_ = db.Close()
	if err != nil || !did {
		return did, err
	}
	for _, suffix := range []string{"", "-wal", "-shm"} {
		_ = os.Remove(path + suffix)
	}
	return true, nil
}

// Close releases the SQLite handle. Safe to call on nil.
func (q *Queue) Close() error {
	if q == nil || q.db == nil {
		return nil
	}
	err := q.db.Close()
	q.db = nil
	return err
}

// Path returns the on-disk location of the queue file.
func (q *Queue) Path() string { return q.path }

// Append enqueues a fact. DedupKey is required (without it the server
// can't fold retries). Duplicate DedupKey is a no-op returning id=0.
func (q *Queue) Append(fact types.Fact) (int64, error) {
	if q == nil || q.db == nil {
		return 0, fmt.Errorf("pending: Append on closed queue")
	}
	if fact.DedupKey == "" {
		return 0, fmt.Errorf("pending: DedupKey required (server can't dedup retries without it)")
	}
	// The server rejects oversized facts on every delivery attempt, so
	// enqueueing one creates a poison row that retries forever.
	if err := types.CheckFactSize(fact.Content); err != nil {
		return 0, fmt.Errorf("pending: %w", err)
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	metaJSON := ""
	if len(fact.Metadata) > 0 {
		b, err := json.Marshal(fact.Metadata)
		if err != nil {
			return 0, fmt.Errorf("pending: marshal metadata: %w", err)
		}
		metaJSON = string(b)
	}

	res, err := q.db.Exec(`
		INSERT OR IGNORE INTO push_queue
			(dedup_key, content, source, timestamp, metadata, project)
			VALUES (?, ?, ?, ?, ?, ?)
	`,
		fact.DedupKey,
		fact.Content,
		string(fact.Source),
		fact.Timestamp.Format(time.RFC3339Nano),
		metaJSON,
		fact.Project,
	)
	if err != nil {
		return 0, fmt.Errorf("pending: insert: %w", err)
	}
	rows, _ := res.RowsAffected()
	if rows == 0 {
		// Already queued — Append is a no-op rather than an error.
		return 0, nil
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// Keys returns the dedup key of every queued row.
func (q *Queue) Keys() (map[string]bool, error) {
	if q == nil || q.db == nil {
		return nil, fmt.Errorf("pending: Keys on closed queue")
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	rows, err := q.db.Query(`SELECT dedup_key FROM push_queue`)
	if err != nil {
		return nil, fmt.Errorf("pending: keys: %w", err)
	}
	defer rows.Close()
	keys := make(map[string]bool)
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			return nil, fmt.Errorf("pending: keys: %w", err)
		}
		keys[k] = true
	}
	return keys, rows.Err()
}

// Remove withdraws queued rows for deleted facts, matched by the fact id
// the queued copy carries in its metadata or by dedup key (rows queued
// before ids rode the queue carry only the key). It returns the removed
// facts, so a caller whose delete then fails can put them back.
//
// A drain that already read a removed row either skips it or, when its
// send was in flight, retracts the just-sent copy (DrainOptions.Retract);
// the caller's own remote delete, run after Remove, covers a send that
// landed first. Together no copy outlives the delete.
func (q *Queue) Remove(ids []types.FactID, dedupKeys []string) ([]types.Fact, error) {
	if q == nil || q.db == nil {
		return nil, fmt.Errorf("pending: Remove on closed queue")
	}
	if len(ids) == 0 && len(dedupKeys) == 0 {
		return nil, nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[string(id)] = true
	}
	keys := make(map[string]bool, len(dedupKeys))
	for _, k := range dedupKeys {
		if k != "" {
			keys[k] = true
		}
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	queued, err := q.snapshot()
	if err != nil {
		return nil, err
	}
	var removed []types.Fact
	for _, r := range queued {
		if !want[r.fact.Metadata["id"]] && !keys[r.fact.DedupKey] {
			continue
		}
		res, err := q.db.Exec(`DELETE FROM push_queue WHERE id = ?`, r.id)
		if err != nil {
			return removed, fmt.Errorf("pending: remove: %w", err)
		}
		if rowsAffected(res) > 0 {
			removed = append(removed, r.fact)
		}
	}
	return removed, nil
}

// Restore re-queues the rows Remove returned that belong to the given
// facts (by id or dedup key): facts a delete withdrew but then did not
// delete, which must still push.
func (q *Queue) Restore(removed []types.Fact, ids []types.FactID, dedupKeys []string) error {
	want := make(map[string]bool, len(ids)+len(dedupKeys))
	for _, id := range ids {
		want[string(id)] = true
	}
	for _, k := range dedupKeys {
		if k != "" {
			want[k] = true
		}
	}
	for _, f := range removed {
		if (f.Metadata["id"] != "" && want[f.Metadata["id"]]) || want[f.DedupKey] {
			if _, err := q.Append(f); err != nil {
				return err
			}
		}
	}
	return nil
}

// SendFunc is invoked per queued fact: nil → row deleted; error →
// row stays with retry_count+1 + last_error.
type SendFunc func(ctx context.Context, fact types.Fact) error

type DrainResult struct {
	Sent    int
	Failed  int
	Skipped int // unprocessed due to context cancellation
	Dropped int // unsyncable rows removed without sending (e.g. over MaxFactSize)
	// Withdrawn counts rows Remove took back mid-drain (their fact was
	// deleted), whether skipped or retracted after sending.
	Withdrawn int
	// Busy is set when another drain held the queue, so this one sent
	// nothing.
	Busy bool
}

// DrainProgress is reported via DrainOptions.OnProgress after every
// send attempt. CLI front-ends use it for inline -v output; production
// hot paths pass no options and skip the callback overhead.
type DrainProgress struct {
	Total   int // initial queue size at start of this drain
	Sent    int
	Failed  int
	Skipped int // unprocessed (only set on the final progress call when ctx expires)
}

// DrainOptions parameterizes Drain. Variadic + optional so existing
// production callers stay unchanged.
type DrainOptions struct {
	OnProgress func(DrainProgress)
	// Retract, when set, is called for a row Remove withdrew while its
	// send was in flight: the remote now holds a copy of a deleted fact.
	Retract func(ctx context.Context, fact types.Fact) error
}

// Drain processes queued facts in FIFO order. Stops on context
// cancellation; send is responsible for its own per-attempt timeout.
//
// Cancellation semantics: if ctx expires mid-drain, returns (result,
// ctx.Err()) where result.Skipped is the count never attempted. Successful
// sends before the deadline are committed (rows deleted) and survive.
// Callers that want to treat clean-partial-drain (failed=0, deadline
// hit) differently from hard failure should check
// errors.Is(err, context.DeadlineExceeded) && result.Failed == 0.
func (q *Queue) Drain(ctx context.Context, send SendFunc, opts ...DrainOptions) (DrainResult, error) {
	var onProgress func(DrainProgress)
	var retract func(context.Context, types.Fact) error
	if len(opts) > 0 {
		onProgress, retract = opts[0].OnProgress, opts[0].Retract
	}

	if q == nil || q.db == nil {
		return DrainResult{}, fmt.Errorf("pending: Drain on closed queue")
	}
	var result DrainResult

	// One drain at a time across processes (the MCP ticker, a write's
	// post-insert push, `shmem push`). Beyond saving duplicate sends,
	// this is what lets a row vanishing mid-send mean Remove withdrew
	// it: no other drainer deletes rows while this one holds the lock.
	// A second drainer skips; the holder sends everything queued.
	release := tryLock(q.drainLockPath())
	if release == nil {
		result.Busy = true
		return result, nil
	}
	defer release()

	// Snapshot under the lock so concurrent Appends don't extend the
	// work indefinitely.
	q.mu.Lock()
	batch, err := q.snapshot()
	q.mu.Unlock()
	if err != nil {
		return result, err
	}
	total := len(batch)

	for _, r := range batch {
		select {
		case <-ctx.Done():
			result.Skipped = total - (result.Sent + result.Failed + result.Dropped + result.Withdrawn)
			if onProgress != nil {
				onProgress(DrainProgress{Total: total, Sent: result.Sent, Failed: result.Failed, Skipped: result.Skipped})
			}
			return result, ctx.Err()
		default:
		}
		// Rows over the server's fact-size cap can never deliver — the
		// remote rejects them on every attempt. Drop instead of retrying
		// forever; the fact is still in the local DB. (Append now rejects
		// these, but rows queued by older builds are already on disk.)
		if err := types.CheckFactSize(r.fact.Content); err != nil {
			q.mu.Lock()
			_, _ = q.db.Exec(`DELETE FROM push_queue WHERE id = ?`, r.id)
			q.mu.Unlock()
			warn.Warnf("sync", "dropped unsyncable fact from pending queue (kept in local DB): %v", err)
			result.Dropped++
			continue
		}
		// A row withdrawn since the snapshot belongs to a deleted fact.
		if !q.queued(r.id) {
			result.Withdrawn++
			continue
		}
		if sendErr := send(ctx, r.fact); sendErr != nil {
			q.mu.Lock()
			_, _ = q.db.Exec(`UPDATE push_queue SET retry_count = retry_count + 1, last_error = ? WHERE id = ?`,
				truncateErr(sendErr.Error()), r.id)
			q.mu.Unlock()
			result.Failed++
			if onProgress != nil {
				onProgress(DrainProgress{Total: total, Sent: result.Sent, Failed: result.Failed})
			}
			continue
		}
		q.mu.Lock()
		res, derr := q.db.Exec(`DELETE FROM push_queue WHERE id = ?`, r.id)
		q.mu.Unlock()
		if derr == nil && rowsAffected(res) == 0 {
			// Withdrawn mid-send: under the drain lock only Remove
			// deletes rows, so the fact was deleted after the check
			// above, and the copy just sent must not outlive it.
			result.Withdrawn++
			if retract != nil {
				if err := retract(ctx, r.fact); err != nil {
					warn.Warnf("sync", "a fact deleted while it was being pushed may remain on the remote: %v", err)
				}
			}
			continue
		}
		result.Sent++
		if onProgress != nil {
			onProgress(DrainProgress{Total: total, Sent: result.Sent, Failed: result.Failed})
		}
	}
	return result, nil
}

type Stats struct {
	Pending     int
	Retried     int       // rows with retry_count > 0
	OldestQueue time.Time // zero if queue empty
	LastError   string    // most recent error message; empty if none
}

func (q *Queue) Stats() (Stats, error) {
	if q == nil || q.db == nil {
		return Stats{}, fmt.Errorf("pending: Stats on closed queue")
	}
	q.mu.Lock()
	defer q.mu.Unlock()

	var s Stats
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM push_queue`).Scan(&s.Pending); err != nil {
		return s, fmt.Errorf("pending: count: %w", err)
	}
	if err := q.db.QueryRow(`SELECT COUNT(*) FROM push_queue WHERE retry_count > 0`).Scan(&s.Retried); err != nil {
		return s, fmt.Errorf("pending: retried count: %w", err)
	}
	if s.Pending > 0 {
		var oldest string
		if err := q.db.QueryRow(`SELECT queued_at FROM push_queue ORDER BY id ASC LIMIT 1`).Scan(&oldest); err == nil {
			if t, perr := time.Parse("2006-01-02 15:04:05", oldest); perr == nil {
				s.OldestQueue = t
			}
		}
		_ = q.db.QueryRow(`SELECT last_error FROM push_queue WHERE last_error != '' ORDER BY id DESC LIMIT 1`).Scan(&s.LastError)
	}
	return s, nil
}

// Clear removes every queued entry. Destructive; only called from
// `shmem admin queue --clear`.
func (q *Queue) Clear() (int, error) {
	if q == nil || q.db == nil {
		return 0, fmt.Errorf("pending: Clear on closed queue")
	}
	// Under the drain lock: a row cleared mid-send must not read as a
	// Remove withdrawal, which would retract a live fact.
	release, err := lock(q.drainLockPath())
	if err != nil {
		return 0, err
	}
	defer release()
	q.mu.Lock()
	defer q.mu.Unlock()
	res, err := q.db.Exec(`DELETE FROM push_queue`)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// RemoveProject withdraws every queued write in project (its primary
// project as written; "" and "default" both name the default project),
// for a project that stops syncing. Under the drain lock, as Clear: a
// write withdrawn here must not still be sent by a drain mid-way.
// Returns how many were withdrawn.
func (q *Queue) RemoveProject(project string) (int, error) {
	if q == nil || q.db == nil {
		return 0, fmt.Errorf("pending: RemoveProject on closed queue")
	}
	release, err := lock(q.drainLockPath())
	if err != nil {
		return 0, err
	}
	defer release()
	q.mu.Lock()
	defer q.mu.Unlock()
	names := []any{project}
	if projects.IsDefault(project) {
		names = []any{"", projects.DefaultProject}
	}
	res, err := q.db.Exec(`DELETE FROM push_queue WHERE project IN (?`+strings.Repeat(", ?", len(names)-1)+`)`, names...)
	if err != nil {
		return 0, fmt.Errorf("pending: remove project: %w", err)
	}
	return int(rowsAffected(res)), nil
}

// --- helpers ---

// drainLockPath is the cross-process lock serializing drains.
func (q *Queue) drainLockPath() string { return filepath.Join(filepath.Dir(q.path), "drain.lock") }

type queuedRow struct {
	id   int64
	fact types.Fact
}

// snapshot reads every queued row in FIFO order. Caller holds q.mu.
func (q *Queue) snapshot() ([]queuedRow, error) {
	rows, err := q.db.Query(`SELECT id, dedup_key, content, source, timestamp, metadata, project FROM push_queue ORDER BY id ASC`)
	if err != nil {
		return nil, fmt.Errorf("pending: snapshot: %w", err)
	}
	defer rows.Close()
	var batch []queuedRow
	for rows.Next() {
		var r queuedRow
		var sourceStr, tsStr, metaJSON string
		if err := rows.Scan(&r.id, &r.fact.DedupKey, &r.fact.Content, &sourceStr, &tsStr, &metaJSON, &r.fact.Project); err != nil {
			return nil, fmt.Errorf("pending: scan: %w", err)
		}
		r.fact.Source = types.Source(sourceStr)
		if t, perr := time.Parse(time.RFC3339Nano, tsStr); perr == nil {
			r.fact.Timestamp = t
		}
		if metaJSON != "" {
			meta := map[string]string{}
			if err := json.Unmarshal([]byte(metaJSON), &meta); err == nil {
				r.fact.Metadata = meta
			}
		}
		batch = append(batch, r)
	}
	return batch, rows.Err()
}

func rowsAffected(res sql.Result) int64 {
	n, _ := res.RowsAffected()
	return n
}

// queued reports whether row id is still in the queue. A read error
// counts as queued: the send goes ahead, as it did before the check.
func (q *Queue) queued(id int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	var one int
	err := q.db.QueryRow(`SELECT 1 FROM push_queue WHERE id = ?`, id).Scan(&one)
	return err != sql.ErrNoRows
}

func truncateErr(s string) string {
	const max = 500
	if len(s) > max {
		return s[:max] + "…"
	}
	return s
}
