package store

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

// A schemaStep is one numbered change to the store's schema. A store
// records each step it has run in schema_migrations and never runs it
// again, so an open of an up-to-date store reads one number instead of
// probing for every change ever made.
//
// Steps are append-only: never edit, reorder or renumber one that has
// shipped. They are separate from PRAGMA user_version, which is bumped
// only when a change would break an older binary (see
// CurrentSchemaVersion); most steps need no bump.
type schemaStep struct {
	id   int
	name string
	// run applies the step inside the runner's transaction, which also
	// records it: it commits whole or not at all, and exactly once
	// across processes. Keep it short: every other writer waits.
	run func(ctx context.Context, c *sql.Conn) error
	// runUnlocked is for a step that takes its own locks, such as the
	// baseline. It must be safe to run twice, since two processes may
	// both run it before either records it.
	runUnlocked func(db *sql.DB, onDiskVersion int) error
}

// schemaSteps lists every step, in order. Add new ones at the end.
var schemaSteps = []schemaStep{
	{id: 1, name: "baseline", runUnlocked: baselineSchema},
}

// baselineSchema brings a store of any earlier shape to the schema that
// numbered steps start from.
func baselineSchema(db *sql.DB, onDiskVersion int) error {
	if err := createTables(db); err != nil {
		return err
	}
	// Data migrations gated on the version the store was stamped with:
	// they scan whole tables.
	if onDiskVersion < 2 {
		if err := migrateMemberships(db); err != nil {
			return err
		}
	}
	if onDiskVersion < 3 {
		if err := migrateRedundantBareMemberships(db); err != nil {
			return err
		}
	}
	return nil
}

// migrateSchema runs the steps the store has not recorded, then the work
// every open checks.
func migrateSchema(db *sql.DB, onDiskVersion int, p *openPace) error {
	if err := applySchemaSteps(db, onDiskVersion); err != nil {
		return err
	}
	return openTasks(db, p)
}

// applySchemaSteps runs the unrecorded steps and then stamps the store
// with this binary's version, before the open's longer work. A recorded
// step never runs again, so an older binary must be shut out from the
// moment one is recorded: writing to a store that still carried its old
// stamp, it could leave rows a step's data migration was there to
// remove.
func applySchemaSteps(db *sql.DB, onDiskVersion int) error {
	if err := runSchemaSteps(db, onDiskVersion, schemaSteps); err != nil {
		return err
	}
	if onDiskVersion >= CurrentSchemaVersion {
		return nil
	}
	_, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", CurrentSchemaVersion))
	return err
}

func runSchemaSteps(db *sql.DB, onDiskVersion int, steps []schemaStep) error {
	applied, err := appliedSchemaStep(db)
	if err != nil {
		return err
	}
	for _, st := range steps {
		if st.id <= applied {
			continue
		}
		if st.runUnlocked != nil {
			if err := st.runUnlocked(db, onDiskVersion); err != nil {
				return fmt.Errorf("schema step %d (%s): %w", st.id, st.name, err)
			}
		}
		if err := withImmediateTx(db, func(c *sql.Conn) error {
			ctx := context.Background()
			if _, err := c.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
				id         INTEGER PRIMARY KEY,
				name       TEXT NOT NULL,
				applied_at TEXT NOT NULL
			)`); err != nil {
				return err
			}
			// Checked again under the write lock: another process may
			// have run the step while this one waited.
			var done int
			if err := c.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE id = ?`, st.id).Scan(&done); err != nil {
				return err
			}
			if done > 0 {
				return nil
			}
			if st.run != nil {
				if err := st.run(ctx, c); err != nil {
					return err
				}
			}
			_, err := c.ExecContext(ctx, `INSERT INTO schema_migrations(id, name, applied_at) VALUES (?, ?, ?)`,
				st.id, st.name, time.Now().UTC().Format(time.RFC3339))
			return err
		}); err != nil {
			return fmt.Errorf("schema step %d (%s): %w", st.id, st.name, err)
		}
	}
	return nil
}

// appliedSchemaStep returns the highest step the store has recorded, 0
// for a store from before steps were recorded. It only reads.
func appliedSchemaStep(db *sql.DB) (int, error) {
	var n int
	err := db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM schema_migrations`).Scan(&n)
	if isNoSuchTable(err) {
		return 0, nil
	}
	return n, err
}
