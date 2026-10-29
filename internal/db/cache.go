package db

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/second-moment-ai/shmem/internal/llm"
)

// Cache holds a long-lived *MemoryDB and invalidates it lazily when
// another process writes to the same SQLite file.
//
// # Why this exists
//
// At 100k facts, a cold Recall rebuilds the temporal (and opt-in embedding)
// indexes from a full table scan. shmem-mcp and the dashboard historically
// called db.Open() at the start of every request — the "disk is ground
// truth" rule kept the architecture simple but paid that rebuild cost on
// every read. Caching the open DB across requests amortizes it. (The keyword
// index is now a persisted SQLite FTS5 index maintained at write time, so it
// no longer contributes to the rebuild cost.)
//
// Cache preserves the disk-is-ground-truth contract — it just stops
// reloading when nothing has actually changed.
//
// Invalidation: SQLite's PRAGMA data_version
//
// SQLite atomically increments PRAGMA data_version on every external
// (cross-connection) write to the database. We snapshot it at load
// time and re-read it on every Get(); if it changed we reload the DB
// from disk. This catches writes made by a sibling process (a CLI
// running `shmem add` in another terminal, hooks firing concurrently,
// etc.) without the cache having to poll or be notified.
//
// One caveat the pragma alone does NOT cover: writes made through the
// SAME database connection do not bump data_version. So when this
// process writes through the cached MemoryDB and wants its NEXT Get()
// to see the new state, the caller must either route the write through
// the cache (so MarkDirty fires) or call MarkDirty() explicitly after
// the write. The cache assumes writes either go through DoWrite()
// (which marks dirty automatically) or are followed by MarkDirty().
//
// Concurrency model
//
//   - Many concurrent readers: Get() takes a read lock for the fast
//     path (cached, data_version unchanged). The MemoryDB returned is
//     safe to use concurrently because *MemoryDB itself uses sync.RWMutex
//     internally for its own operations.
//   - At most one reloader: a stale data_version triggers a reload
//     under the write lock so only one goroutine pays the Open() cost.
//   - DoWrite() serializes write callbacks under the write lock to keep
//     dirty-marking and the SQLite write in the same critical section.
type Cache struct {
	path string
	llm  llm.LLM

	mu          sync.RWMutex
	db          *MemoryDB
	dataVersion int64
	dirty       bool

	// loadCount is bumped every time Open() is invoked to fill the
	// cache. Tests assert on it to confirm the hit path doesn't
	// reload; production code shouldn't need to look at it.
	loadCount atomic.Int64
}

// NewCache constructs a cache pointed at the given DB path. The
// MemoryDB is loaded eagerly so the first Get() is fast and so
// configuration errors surface at startup rather than on the first
// MCP request.
func NewCache(path string, l llm.LLM) (*Cache, error) {
	c := &Cache{
		path: path,
		llm:  l,
	}
	if err := c.load(); err != nil {
		return nil, err
	}
	return c, nil
}

// NewCacheFromDB wraps an already-open *MemoryDB. Tests use this to
// avoid the Open() round trip when they've already built a DB for
// setup. Production code should prefer NewCache.
//
// The cache takes ownership of the DB — Close() will close it.
func NewCacheFromDB(d *MemoryDB) (*Cache, error) {
	if d == nil {
		return nil, fmt.Errorf("NewCacheFromDB: db is nil")
	}
	c := &Cache{
		path: d.Path(),
		llm:  d.llm,
		db:   d,
	}
	dv, err := d.Store.DataVersion()
	if err != nil {
		return nil, fmt.Errorf("read data_version: %w", err)
	}
	c.dataVersion = dv
	c.loadCount.Store(1)
	return c, nil
}

// load opens the DB and snapshots the data_version. Callers must hold
// the write lock (or have exclusive access during construction).
func (c *Cache) load() error {
	d, err := Open(c.path, c.llm, nil)
	if err != nil {
		if c.db != nil {
			_ = c.db.Close()
			c.db = nil
		}
		return fmt.Errorf("cache load %s: %w", c.path, err)
	}
	dv, err := d.Store.DataVersion()
	if err != nil {
		_ = d.Close()
		if c.db != nil {
			_ = c.db.Close()
			c.db = nil
		}
		return fmt.Errorf("cache load %s: read data_version: %w", c.path, err)
	}
	// Carry the built in-process indexes over rather than rebuilding them:
	// a reload follows every write, ours or another process's, and on a
	// large store a rebuild costs seconds. They catch up on first use.
	if c.db != nil {
		d.adoptIndexes(c.db)
		// Best-effort — a Close error shouldn't block the new load.
		_ = c.db.Close()
	}
	c.db = d
	c.dataVersion = dv
	c.dirty = false
	c.loadCount.Add(1)
	return nil
}

// Get returns the cached MemoryDB if the on-disk state hasn't changed,
// otherwise reloads from disk before returning.
//
// The returned *MemoryDB is safe to use concurrently with other Get
// callers but the cache may reload it under another caller's feet. In
// practice that's fine: MemoryDB's own RWMutex serializes reads against
// the reload (which goes through Close() on the old handle), and the
// reload only happens while c.mu is held exclusively. A reader that
// captures the *MemoryDB pointer and lets its lock go before using it
// could in principle race with a concurrent reload that closes the
// handle. Callers in this codebase always use the result synchronously
// within the request scope, so that pattern is fine.
func (c *Cache) Get() (*MemoryDB, error) {
	// Fast path: read lock, check data_version, return cached.
	c.mu.RLock()
	if c.db != nil && !c.dirty {
		dv, err := c.db.Store.DataVersion()
		if err == nil && dv == c.dataVersion {
			d := c.db
			c.mu.RUnlock()
			return d, nil
		}
		// Either the pragma read failed or another process wrote.
		// Fall through to the reload path.
	}
	c.mu.RUnlock()

	// Slow path: exclusive lock, re-check (another goroutine may have
	// reloaded while we were upgrading), reload if still stale.
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.db != nil && !c.dirty {
		dv, err := c.db.Store.DataVersion()
		if err == nil && dv == c.dataVersion {
			return c.db, nil
		}
	}

	if err := c.load(); err != nil {
		return nil, err
	}
	return c.db, nil
}

// MarkDirty forces the next Get() to reload the DB from disk.
//
// Use this after a same-connection write that won't bump
// PRAGMA data_version (any write through the *MemoryDB this cache
// is currently holding). DoWrite() calls MarkDirty for you; this
// entry point exists for code paths that take *MemoryDB directly
// from Get() and then mutate it.
func (c *Cache) MarkDirty() {
	c.mu.Lock()
	c.dirty = true
	c.mu.Unlock()
}

// Invalidate is a synonym for MarkDirty. Provided because either name
// is plausible at the call site and we don't want to relitigate the
// choice everywhere.
func (c *Cache) Invalidate() {
	c.MarkDirty()
}

// DoWrite runs fn with the cached *MemoryDB under the cache's write
// lock, marking the cache dirty on return regardless of whether fn
// returned an error. The dirty bit makes the next Get() observe the
// write through a fresh reload — which is what preserves the
// disk-is-ground-truth contract for cross-process readers.
//
// fn should perform its write and then call memDB.Save() — the same
// shape as the existing flock-guarded handlers in mcpserver. The
// caller still holds the inter-process flock around the whole Cache
// operation when concurrent shmem-mcp / CLI writers could race.
//
// We mark dirty unconditionally (even on fn error) because the write
// may have partially landed before failing, and the cost of an extra
// reload is much smaller than the cost of serving a stale read after
// a half-applied write.
func (c *Cache) DoWrite(fn func(*MemoryDB) error) error {
	c.mu.Lock()
	defer func() {
		c.dirty = true
		c.mu.Unlock()
	}()
	if c.db == nil {
		if err := c.load(); err != nil {
			return err
		}
	}
	return fn(c.db)
}

// LoadCount returns how many times the cache has loaded the DB from
// disk. Tests assert on this to confirm the cache hits rather than
// reloads on the warm path. Production callers shouldn't need it.
func (c *Cache) LoadCount() int64 {
	return c.loadCount.Load()
}

// Path returns the DB path this cache is pointed at.
func (c *Cache) Path() string {
	return c.path
}

// Close releases the underlying MemoryDB. Idempotent; safe to call
// multiple times.
func (c *Cache) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.db == nil {
		return nil
	}
	err := c.db.Close()
	c.db = nil
	return err
}
