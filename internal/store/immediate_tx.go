package store

import (
	"context"
	"database/sql"
	"fmt"
)

// withImmediateTx runs fn inside a BEGIN IMMEDIATE transaction on one
// pooled connection, committing when fn returns nil and rolling back
// otherwise. IMMEDIATE takes the write lock before the first statement,
// so contention with another process waits out busy_timeout. A
// transaction from db.Begin is deferred: it starts as a read and, in WAL
// mode, fails at once with SQLITE_BUSY if it must upgrade to a write
// after another connection has written.
func withImmediateTx(db *sql.DB, fn func(*sql.Conn) error) error {
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	return immediateTxOn(ctx, c, fn)
}

// immediateTxOn runs fn inside a BEGIN IMMEDIATE transaction on c.
func immediateTxOn(ctx context.Context, c *sql.Conn, fn func(*sql.Conn) error) error {
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return fmt.Errorf("begin immediate: %w", err)
	}
	if err := fn(c); err != nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
		return err
	}
	if _, err := c.ExecContext(ctx, "COMMIT"); err != nil {
		_, _ = c.ExecContext(ctx, "ROLLBACK")
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
