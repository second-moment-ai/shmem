package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/types"
)

// TestBusyTimeoutSetOnEveryPooledConnection pins the DSN mechanism: the
// timeout must arrive via the connection string so that every connection
// database/sql opens gets it, not just the first. A `PRAGMA busy_timeout`
// exec would pass this test's first probe and fail the second.
func TestBusyTimeoutSetOnEveryPooledConnection(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	ctx := context.Background()
	// Hold two connections open at once to force the pool past one.
	c1, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	c2, err := s.db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()

	for i, c := range []*sql.Conn{c1, c2} {
		var ms int
		if err := c.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&ms); err != nil {
			t.Fatal(err)
		}
		if ms <= 0 {
			t.Errorf("connection %d: busy_timeout = %d, want > 0", i+1, ms)
		}
	}
}

// TestConcurrentWriterWaitsInsteadOfLocking reproduces the multi-process
// contention that produced "database is locked" capture-hook failures: a
// second handle holds the write lock while the store inserts. With
// busy_timeout unset the insert fails immediately; with it set the insert
// waits the blocker out and succeeds.
func TestConcurrentWriterWaitsInsteadOfLocking(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// A separate raw handle stands in for another process (hook, MCP
	// server). BEGIN IMMEDIATE takes the write lock up front.
	blocker, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Close()
	ctx := context.Background()
	conn, err := blocker.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	release := make(chan struct{})
	go func() {
		time.Sleep(300 * time.Millisecond)
		if _, err := conn.ExecContext(ctx, "COMMIT"); err != nil {
			t.Errorf("release write lock: %v", err)
		}
		close(release)
	}()

	if err := s.Add(types.NewFact("written under contention", types.SourceUser)); err != nil {
		t.Fatalf("Add while another process held the write lock: %v", err)
	}
	<-release
}

// synchronous=NORMAL holds on every pooled connection, not just the
// first: like busy_timeout it is per-connection, so it is set in the DSN.
func TestSynchronousNormalOnEveryConnection(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	var conns []*sql.Conn
	for range 3 {
		c, err := s.db.Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		conns = append(conns, c)
	}
	for i, c := range conns {
		var mode int
		if err := c.QueryRowContext(ctx, "PRAGMA synchronous").Scan(&mode); err != nil {
			t.Fatal(err)
		}
		if mode != 1 {
			t.Errorf("connection %d: synchronous = %d, want 1 (NORMAL)", i, mode)
		}
	}
}
