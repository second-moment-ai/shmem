package mcpserver

import (
	"path/filepath"
	"strings"
	"sync"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
)

// dbCacheRegistry holds a *db.Cache per resolved DB path. The MCP
// server runs as a long-lived process; instead of re-opening the
// MemoryDB on every request (which rebuilds keyword + temporal indexes
// from a full table scan — ~10s at 100k facts), we keep one cache per
// path and let SQLite's PRAGMA data_version invalidate it when another
// process writes.
//
// Multi-tenant note: when a request comes in scoped to another user
// (cross-user share), the DB path resolves to the OWNER's data root.
// That gets its own cache entry. Single-user STDIO mode resolves the
// same path every call, so the registry stays tiny in practice.
type dbCacheRegistry struct {
	mu      sync.Mutex
	entries map[string]*db.Cache
}

// globalCacheRegistry is the package-level registry shared by every
// handler. It exists for the lifetime of the shmem-mcp process; we
// don't proactively evict entries because the number of distinct DB
// paths a server sees is small (one per user it serves).
var globalCacheRegistry = &dbCacheRegistry{
	entries: make(map[string]*db.Cache),
}

// get returns the cache for the given path, creating it on demand.
// Caller still passes the routing LLM; the DB constructor stores it but the
// default keyword + temporal retrieval path never calls it.
func (r *dbCacheRegistry) get(path string, l llm.LLM) (*db.Cache, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c, ok := r.entries[path]; ok {
		return c, nil
	}
	c, err := db.NewCache(path, l)
	if err != nil {
		return nil, err
	}
	r.entries[path] = c
	return c, nil
}

// markDirty marks the cache for path as dirty so the next Get reloads
// from disk. No-op when no cache exists for the path yet (the writer
// must have used the legacy LoadDBScoped path, which doesn't go
// through the cache at all).
func (r *dbCacheRegistry) markDirty(path string) {
	r.mu.Lock()
	c, ok := r.entries[path]
	r.mu.Unlock()
	if ok {
		c.MarkDirty()
	}
}

// closeAll closes every cache and resets the registry. Used by tests
// to keep state isolated between runs.
func (r *dbCacheRegistry) closeAll() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for path, c := range r.entries {
		_ = c.Close()
		delete(r.entries, path)
	}
}

// StopRankBackfills stops the idle ranking backfill of every cached
// store (see db.Cache.StopBackfill), for a process about to exit or
// replace itself. The caches stay usable.
func StopRankBackfills() {
	r := globalCacheRegistry
	r.mu.Lock()
	caches := make([]*db.Cache, 0, len(r.entries))
	for _, c := range r.entries {
		caches = append(caches, c)
	}
	r.mu.Unlock()
	for _, c := range caches {
		c.StopBackfill()
	}
}

// ResetCacheForTests drops every cached DB and is intended for use
// only from tests. Exported (capitalized) because some tests live in
// a separate package and need to call it; named verbosely so anyone
// stumbling on it in production code thinks twice.
func ResetCacheForTests() {
	globalCacheRegistry.closeAll()
}

// cachedDB borrows a *db.MemoryDB from the process-level cache. The
// caller must not Close it; it must call release when done, typically
// with defer, so a concurrent reload can close the handle it replaced.
// This is the supported entry point for every read-path handler.
//
// After a write through the returned DB, callers must mark the cache
// dirty (markCacheDirty) so the next Get reloads. Writes done through
// the dedicated cacheDoWrite helper handle that bookkeeping.
func cachedDB(l llm.LLM, scope RequestScope) (d *db.MemoryDB, path string, release func(), err error) {
	path, err = GetDBPathScoped(scope)
	if err != nil {
		return nil, "", func() {}, err
	}
	c, err := globalCacheRegistry.get(path, l)
	if err != nil {
		return nil, "", func() {}, err
	}
	d, release, err = c.Get()
	if err != nil {
		return nil, "", release, err
	}
	return d, path, release, nil
}

// markCacheDirty marks the cache entry for the given resolved DB
// path as dirty. Callers use it after a same-connection write so the
// next read reloads.
func markCacheDirty(path string) {
	globalCacheRegistry.markDirty(path)
}

// DropCachesUnder closes and forgets every cached DB whose file is under
// root, for a process that has just deleted an account's data root (see
// package accountdelete): the handles would otherwise keep the deleted
// files' space, and their indexes in memory, until the process exits. A
// request that reaches the path later opens it afresh.
func DropCachesUnder(root string) int {
	root = filepath.Clean(root)
	r := globalCacheRegistry
	r.mu.Lock()
	var drop []*db.Cache
	for path, c := range r.entries {
		if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			drop = append(drop, c)
			delete(r.entries, path)
		}
	}
	r.mu.Unlock()
	for _, c := range drop {
		_ = c.Close()
	}
	return len(drop)
}
