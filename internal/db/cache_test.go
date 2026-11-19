package db

import (
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// seedDB creates a MemoryDB at a temp dir and inserts a few facts so
// Open() has real state to load.
func seedDB(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	d, err := Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("seed Open: %v", err)
	}
	for i := 0; i < 5; i++ {
		if _, err := d.Insert("seed fact", types.SourceUser, time.Now(), nil); err != nil {
			t.Fatalf("seed Insert: %v", err)
		}
	}
	if err := d.Save(); err != nil {
		t.Fatalf("seed Save: %v", err)
	}
	if err := d.Close(); err != nil {
		t.Fatalf("seed Close: %v", err)
	}
	return dir
}

func TestCacheHitDoesNotReload(t *testing.T) {
	dir := seedDB(t)

	c, err := NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	defer c.Close()

	startLoads := c.LoadCount()

	// Repeated Gets should never trigger a reload — data_version
	// hasn't changed and we haven't marked dirty.
	const N = 50
	for i := 0; i < N; i++ {
		d, err := c.Get()
		if err != nil {
			t.Fatalf("Get(%d): %v", i, err)
		}
		if d == nil {
			t.Fatalf("Get(%d): nil db", i)
		}
	}
	if got := c.LoadCount(); got != startLoads {
		t.Fatalf("LoadCount: hit path reloaded %d times (want %d)", got-startLoads, 0)
	}
}

func TestCacheExternalWriterInvalidates(t *testing.T) {
	dir := seedDB(t)

	c, err := NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	defer c.Close()

	startLoads := c.LoadCount()

	// Confirm one warm Get is a cache hit.
	if _, err := c.Get(); err != nil {
		t.Fatalf("warm Get: %v", err)
	}
	if got := c.LoadCount() - startLoads; got != 0 {
		t.Fatalf("warm Get reloaded %d times (want 0)", got)
	}

	// Simulate another process writing: open a SECOND sql.DB connection
	// directly to the SQLite file and run an INSERT. PRAGMA data_version
	// on the cache's connection must bump.
	sqlitePath := filepath.Join(dir, "facts", "shmem.db")
	side, err := sql.Open("sqlite", sqlitePath+"?_journal_mode=WAL")
	if err != nil {
		t.Fatalf("side open: %v", err)
	}
	defer side.Close()

	// Insert a row through the side connection. We're going through raw
	// SQL on purpose — the goal is to simulate an external writer, not
	// a same-process FactStore write.
	_, err = side.Exec(`INSERT INTO facts
		(id, content, source, timestamp, metadata, caller_user, caller_agent, owner_user, remote_id, dedup_key)
		VALUES (?, ?, ?, ?, NULL, '', '', '', '', NULL)`,
		string(types.NewFactID()), "external write", "user", time.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("side insert: %v", err)
	}

	// Get() should now reload.
	d, err := c.Get()
	if err != nil {
		t.Fatalf("post-external Get: %v", err)
	}
	if got := c.LoadCount() - startLoads; got != 1 {
		t.Fatalf("LoadCount: expected exactly 1 reload after external write, got %d", got)
	}

	// And the reloaded DB sees the new row.
	n, err := d.Len()
	if err != nil {
		t.Fatalf("Len: %v", err)
	}
	if n != 6 {
		t.Fatalf("post-reload Len = %d (want 6)", n)
	}
}

func TestCacheMarkDirtyForcesReload(t *testing.T) {
	dir := seedDB(t)

	c, err := NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	defer c.Close()

	startLoads := c.LoadCount()

	// Warm-up Get — no reload.
	if _, err := c.Get(); err != nil {
		t.Fatalf("warm Get: %v", err)
	}
	if got := c.LoadCount() - startLoads; got != 0 {
		t.Fatalf("warm Get reloaded %d times (want 0)", got)
	}

	c.MarkDirty()

	if _, err := c.Get(); err != nil {
		t.Fatalf("post-dirty Get: %v", err)
	}
	if got := c.LoadCount() - startLoads; got != 1 {
		t.Fatalf("LoadCount: MarkDirty did not force a reload (got %d)", got)
	}
}

func TestCacheDoWriteVisibleImmediately(t *testing.T) {
	dir := seedDB(t)

	c, err := NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	defer c.Close()

	// Same-connection write through DoWrite. The cache must mark itself
	// dirty so the next Get sees the fresh state.
	err = c.DoWrite(func(d *MemoryDB) error {
		_, err := d.Insert("write through cache", types.SourceUser, time.Now(), nil)
		if err != nil {
			return err
		}
		return d.Save()
	})
	if err != nil {
		t.Fatalf("DoWrite: %v", err)
	}

	d, err := c.Get()
	if err != nil {
		t.Fatalf("post-write Get: %v", err)
	}
	n, err := d.Len()
	if err != nil {
		t.Fatalf("Len: %v", err)
	}
	if n != 6 {
		t.Fatalf("post-write Len = %d (want 6 = 5 seed + 1)", n)
	}
}

func TestCacheConcurrentGetsAndWrites(t *testing.T) {
	// Run it under -race to catch unsynchronized state access between
	// Get / MarkDirty / DoWrite / Close. Readers also check their own
	// errors, so a reload that closes a handle mid-read fails the test.
	dir := seedDB(t)

	c, err := NewCache(dir, llm.NewMockLLM())
	if err != nil {
		t.Fatalf("NewCache: %v", err)
	}
	defer c.Close()

	const readers = 8
	const writers = 4
	const itersPerReader = 100
	const itersPerWriter = 25

	var wg sync.WaitGroup
	for i := 0; i < readers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < itersPerReader; j++ {
				d, err := c.Get()
				if err != nil {
					t.Errorf("reader Get: %v", err)
					return
				}
				// A reload closes the handle it replaces, so a reader still
				// using that handle must not fail. Recall runs several
				// queries, which widens the window a reload could land in.
				if _, err := d.Len(); err != nil {
					t.Errorf("reader Len: %v", err)
					return
				}
				if _, err := d.Recall("seed fact concurrent", 20, 4000); err != nil {
					t.Errorf("reader Recall: %v", err)
					return
				}
			}
		}()
	}
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < itersPerWriter; j++ {
				err := c.DoWrite(func(d *MemoryDB) error {
					_, err := d.Insert("concurrent", types.SourceUser, time.Now(), nil)
					if err != nil {
						return err
					}
					return d.Save()
				})
				if err != nil {
					t.Errorf("writer DoWrite: %v", err)
					return
				}
			}
		}(i)
	}
	wg.Wait()

	// Final consistency check: facts should equal 5 seed + writers *
	// itersPerWriter.
	d, err := c.Get()
	if err != nil {
		t.Fatalf("final Get: %v", err)
	}
	n, err := d.Len()
	if err != nil {
		t.Fatalf("final Len: %v", err)
	}
	expected := 5 + writers*itersPerWriter
	if n != expected {
		t.Fatalf("final Len = %d, want %d", n, expected)
	}
}

func TestCacheFromDB(t *testing.T) {
	dir := seedDB(t)
	d, err := Open(dir, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	c, err := NewCacheFromDB(d)
	if err != nil {
		t.Fatalf("NewCacheFromDB: %v", err)
	}
	defer c.Close()
	got, err := c.Get()
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got != d {
		t.Fatalf("Get: wrapped DB not returned")
	}
	if c.LoadCount() != 1 {
		t.Fatalf("LoadCount = %d (want 1)", c.LoadCount())
	}
}
