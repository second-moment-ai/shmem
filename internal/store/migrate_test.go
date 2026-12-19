package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// forgetSchemaSteps turns a store back into one from before steps were
// recorded, as far as the runner can tell. Tests that rebuild an older
// store by dropping what a later release added run it too, so the next
// open upgrades the store as it would a real older one.
const forgetSchemaSteps = `DROP TABLE IF EXISTS schema_migrations`

func rawDB(t *testing.T, dir string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "shmem.db")+"?_journal_mode=WAL&"+busyTimeoutPragma)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func recordedSteps(t *testing.T, db *sql.DB) []string {
	t.Helper()
	rows, err := db.Query(`SELECT name FROM schema_migrations ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestOpenRecordsBaselineOnce(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()

	db := rawDB(t, dir)
	if got := recordedSteps(t, db); len(got) != 1 || got[0] != "baseline" {
		t.Fatalf("recorded steps = %v, want [baseline]", got)
	}
	var stamp string
	if err := db.QueryRow(`SELECT applied_at FROM schema_migrations WHERE id = 1`).Scan(&stamp); err != nil {
		t.Fatal(err)
	}

	// A second open leaves the record alone and writes nothing.
	var before, after int64
	if err := db.QueryRow(`PRAGMA data_version`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if err := db.QueryRow(`PRAGMA data_version`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("reopening an up-to-date store wrote to it (data_version %d -> %d)", before, after)
	}
}

// A store written before steps were recorded has the schema but no
// record; its next open records the baseline and keeps its facts.
func TestOpenBaselinesOlderStore(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db := rawDB(t, dir)
	if _, err := db.Exec(`INSERT INTO facts(id, content, source, timestamp) VALUES ('f1', 'kept', 'user', '2026-01-02T03:04:05Z')`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(forgetSchemaSteps); err != nil {
		t.Fatal(err)
	}

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	if got := recordedSteps(t, db); len(got) != 1 || got[0] != "baseline" {
		t.Fatalf("recorded steps = %v, want [baseline]", got)
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM facts WHERE id = 'f1'`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("fact after baselining: n=%d err=%v", n, err)
	}
}

func TestRunSchemaStepsRunsEachOnce(t *testing.T) {
	dir := t.TempDir()
	db := rawDB(t, dir)
	runs := 0
	steps := []schemaStep{
		{id: 1, name: "one", run: func(ctx context.Context, c *sql.Conn) error {
			runs++
			_, err := c.ExecContext(ctx, `CREATE TABLE one (x INTEGER)`)
			return err
		}},
	}
	for i := 0; i < 3; i++ {
		if err := runSchemaSteps(db, 0, steps); err != nil {
			t.Fatal(err)
		}
	}
	if runs != 1 {
		t.Errorf("step ran %d times, want 1", runs)
	}

	// A later release appends a step: only the new one runs.
	steps = append(steps, schemaStep{id: 2, name: "two", run: func(ctx context.Context, c *sql.Conn) error {
		_, err := c.ExecContext(ctx, `CREATE TABLE two (x INTEGER)`)
		return err
	}})
	if err := runSchemaSteps(db, 0, steps); err != nil {
		t.Fatal(err)
	}
	if runs != 1 {
		t.Errorf("first step ran again (%d runs)", runs)
	}
	if got := strings.Join(recordedSteps(t, db), ","); got != "one,two" {
		t.Errorf("recorded steps = %s, want one,two", got)
	}
}

// A step that fails leaves no trace: its changes roll back, it is not
// recorded, and the next open runs it again.
func TestRunSchemaStepsFailedStepRollsBack(t *testing.T) {
	dir := t.TempDir()
	db := rawDB(t, dir)
	fail := true
	steps := []schemaStep{
		{id: 1, name: "flaky", run: func(ctx context.Context, c *sql.Conn) error {
			if _, err := c.ExecContext(ctx, `CREATE TABLE half (x INTEGER)`); err != nil {
				return err
			}
			if fail {
				return errors.New("boom")
			}
			return nil
		}},
	}
	if err := runSchemaSteps(db, 0, steps); err == nil {
		t.Fatal("failing step returned no error")
	}
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('half', 'schema_migrations')`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("a failed step left %d tables behind, want 0", n)
	}
	if applied, err := appliedSchemaStep(db); err != nil || applied != 0 {
		t.Errorf("applied = %d, err = %v after a failed step, want 0", applied, err)
	}

	fail = false
	if err := runSchemaSteps(db, 0, steps); err != nil {
		t.Fatal(err)
	}
	if got := recordedSteps(t, db); len(got) != 1 {
		t.Errorf("recorded steps after retry = %v, want one", got)
	}
}

// The baseline runs once per store, so a change to it never reaches a
// store that already has it. This fails when the baseline's schema
// changes: put the change in a new step in schemaSteps instead, and leave
// the baseline as it is.
func TestBaselineSchemaFrozen(t *testing.T) {
	const want = "ac6ee40dec81852612c9082af881fc467398af5dc26632b741de23f3a8c1d6a3"

	db := rawDB(t, t.TempDir())
	if err := baselineSchema(db, 0); err != nil {
		t.Fatal(err)
	}
	rows, err := db.Query(`SELECT type || '|' || name || '|' || COALESCE(sql, '') FROM sqlite_master ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	h := sha256.New()
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		h.Write([]byte(strings.Join(strings.Fields(line), " ") + "\n"))
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("baseline schema hash = %s, want %s\n"+
			"The baseline changed. Stores that already ran it will never see the change:\n"+
			"add a step to schemaSteps instead.", got, want)
	}
}

// A store is stamped with this binary's version as soon as its steps are
// recorded, before the rest of the open: an older binary is shut out from
// then on, since a recorded step's data migration never runs again.
func TestStepsStampTheStoreBeforeOpenTasks(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	db := rawDB(t, dir)
	if _, err := db.Exec(forgetSchemaSteps + `; PRAGMA user_version = 2`); err != nil {
		t.Fatal(err)
	}
	if err := applySchemaSteps(db, 2); err != nil {
		t.Fatal(err)
	}
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil || v != CurrentSchemaVersion {
		t.Fatalf("user_version once the steps are recorded = %d, %v; want %d", v, err, CurrentSchemaVersion)
	}
	if got := recordedSteps(t, db); len(got) == 0 {
		t.Fatal("no step recorded")
	}
}
