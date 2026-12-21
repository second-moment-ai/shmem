package usage

import (
	"database/sql"
	"fmt"
	"strconv"
	"strings"
)

// The usage log lives in shmem.db, beside the facts, as an extension of
// the two log tables the store has always kept:
//
//   - activity_log, one row per ask, recall or insert, gains the read
//     columns below. A read's row carries them; an insert's row, and any
//     row an older binary or SHMEM_USAGE=off writes, leaves them empty
//     (NULL, or '' for the text columns). The read's kind is event_type,
//     its requester caller_user and caller_agent, and its time ts_ms.
//     Its outcome is status; see Outcome for how C2's ok / abstain /
//     error map onto it.
//   - retrievals, one row per fact a read returned, gains read_id (the
//     activity_log row it belongs to), rank (1-based place in what the
//     read returned; NULL for a cited fact the read did not itself
//     return, such as a remote answer's), cited (1 when the answer cited
//     the fact, 0 when it was only returned) and origin (whose the cited
//     fact is: self, other_agent, other_host or other_person).
//   - hook_runs (one row per capture hook invocation) and sessions (the
//     agent sessions seen) are new tables.
//   - log_meta holds the schema version (usage_schema) and the last
//     retention prune (last_prune_ms).
//
// The schema is added beside the store's own, never in its CREATE
// statements, and without a store schema-version bump: older binaries
// ignore the new columns and tables and keep inserting rows their way.
// The store runs Migrate best-effort (see internal/store); readers and
// direct writers check SchemaReady and treat a store without it as having
// no usage yet.

// LogSchemaVersion is the usage log schema this package writes, kept in
// log_meta under usageSchemaKey. Version 2 added cli_join_hash in place
// of query_hash (see activityColumns); version 3 added uptake and
// uptake_reason; version 4 added hook_runs.shell_read (see
// hookRunColumns).
const LogSchemaVersion = 4

// readerSchemaVersion is the oldest usage log schema the readers accept.
// A version 2 store has everything they read but uptake, which they then
// count as zero; requiring version 3 would blank `shmem stats` and the
// status line on such a store until a writer next migrated it.
const readerSchemaVersion = 2

const (
	usageSchemaKey = "usage_schema"
	lastPruneKey   = "last_prune_ms"
)

// DBTX is what the writers and readers here need: a *sql.DB, a *sql.Tx,
// or the store's adapter over a *sql.Conn.
type DBTX interface {
	Exec(query string, args ...any) (sql.Result, error)
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

type column struct{ name, decl string }

// activityColumns are the read columns added to activity_log, with C2's
// names and types. Counts and timings are NULL on rows that are not
// reads, so an insert's row holds nothing it did not measure.
var activityColumns = []column{
	{"read_id", "TEXT"},
	{"surface", "TEXT NOT NULL DEFAULT ''"},
	{"session_id", "TEXT NOT NULL DEFAULT ''"},
	{"session_source", "TEXT NOT NULL DEFAULT ''"},
	{"tool_use_id", "TEXT NOT NULL DEFAULT ''"},
	{"cwd_hash", "TEXT NOT NULL DEFAULT ''"},
	{"branch", "TEXT NOT NULL DEFAULT ''"},
	{"project", "TEXT NOT NULL DEFAULT ''"},
	{"cross_user", "INTEGER NOT NULL DEFAULT 0"},
	{"abstain_reason", "TEXT NOT NULL DEFAULT ''"},
	{"model", "TEXT NOT NULL DEFAULT ''"},
	{"retrieval_ms", "INTEGER"},
	{"synthesis_ms", "INTEGER"},
	{"total_ms", "INTEGER"},
	{"n_retrieved", "INTEGER"},
	{"n_cited", "INTEGER"},
	// cli_join_hash is HashCLIJoin of a CLI read's question. It is set only
	// on `shmem ask` / `shmem query` rows, and its one use is to break a tie
	// when the Bash hook links a CLI read to the tool call that ran it (see
	// JoinCLIRead); MCP reads are linked by the tool-use id their client
	// sends, and dashboard reads have no tool call. It is not a key for
	// counting or grouping questions: read facts (kind=read) hold the text.
	{"cli_join_hash", "TEXT"},
	// query_hash is cli_join_hash's name in schema version 1 (v0.3.49 to
	// v0.3.51). Those binaries write it by name, so it stays in the schema,
	// new stores included, though this package no longer writes or reads
	// it; version 2's migration copies it into cli_join_hash.
	{"query_hash", "TEXT"},
	// uptake is whether the agent took up a cited ask's answer (see
	// internal/uptake): taken, not_taken or undetermined, with
	// uptake_reason saying why when undetermined. NULL until the ask is
	// evaluated, after its window closes; asks that cited nothing or
	// have no session are never evaluated.
	{"uptake", "TEXT"},
	{"uptake_reason", "TEXT"},
}

// retrievalColumns are the columns added to retrievals.
var retrievalColumns = []column{
	{"read_id", "TEXT"},
	{"rank", "INTEGER"},
	{"cited", "INTEGER"},
	{"origin", "TEXT"},
}

// hookRunColumns are the columns added to hook_runs after its first
// version. They are added after schemaStatements, which create the table.
var hookRunColumns = []column{
	// shell_read is what a Bash PostToolUse hook found about whether the
	// call was a shmem read, by both of its tests (see the ShellRead
	// values): the command text, and a CLI read in the usage log claimed
	// for the call. '' on every other run.
	{"shell_read", "TEXT NOT NULL DEFAULT ''"},
}

// schemaStatements run after the columns are in place. The activity_log
// indexes are partial on read rows, so the store's many insert rows cost
// them nothing; queries name the same condition to use them.
var schemaStatements = []string{
	`CREATE UNIQUE INDEX IF NOT EXISTS idx_activity_read_id ON activity_log(read_id) WHERE read_id IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_activity_read_ts ON activity_log(ts_ms) WHERE read_id IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_activity_session ON activity_log(session_id, ts_ms) WHERE read_id IS NOT NULL`,
	`CREATE INDEX IF NOT EXISTS idx_activity_tool_use ON activity_log(tool_use_id) WHERE tool_use_id <> ''`,
	`CREATE INDEX IF NOT EXISTS idx_activity_cli_join_hash ON activity_log(cli_join_hash, ts_ms) WHERE cli_join_hash IS NOT NULL`,
	// Version 1 to 2: carry query_hash over, once (Migrate runs only below
	// the current version), and drop its index, which nothing reads now.
	`UPDATE activity_log SET cli_join_hash = query_hash WHERE query_hash IS NOT NULL AND cli_join_hash IS NULL`,
	`DROP INDEX IF EXISTS idx_activity_query_hash`,
	// The asks still waiting for an uptake verdict; its condition is
	// UptakePendingSQL, which the evaluators query by.
	`CREATE INDEX IF NOT EXISTS idx_activity_uptake_pending ON activity_log(session_id, ts_ms) WHERE ` + UptakePendingSQL,
	`CREATE INDEX IF NOT EXISTS idx_retrievals_read_id ON retrievals(read_id) WHERE read_id IS NOT NULL`,
	`CREATE TABLE IF NOT EXISTS hook_runs (
		id          INTEGER PRIMARY KEY AUTOINCREMENT,
		ts_ms       INTEGER NOT NULL,
		agent       TEXT NOT NULL DEFAULT '',
		event       TEXT NOT NULL DEFAULT '',
		session_id  TEXT NOT NULL DEFAULT '',
		tool_use_id TEXT NOT NULL DEFAULT '',
		outcome     TEXT NOT NULL,
		skip_reason TEXT NOT NULL DEFAULT '',
		duration_ms INTEGER NOT NULL DEFAULT 0,
		fact_id     TEXT NOT NULL DEFAULT ''
	)`,
	`CREATE INDEX IF NOT EXISTS idx_hook_runs_ts ON hook_runs(ts_ms)`,
	`CREATE INDEX IF NOT EXISTS idx_hook_runs_session ON hook_runs(session_id, ts_ms)`,
	`CREATE TABLE IF NOT EXISTS sessions (
		session_id TEXT PRIMARY KEY,
		agent      TEXT NOT NULL DEFAULT '',
		cwd_hash   TEXT NOT NULL DEFAULT '',
		first_seen INTEGER NOT NULL,
		last_seen  INTEGER NOT NULL
	)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_cwd ON sessions(cwd_hash, last_seen)`,
	`CREATE INDEX IF NOT EXISTS idx_sessions_last_seen ON sessions(last_seen)`,
	`CREATE TABLE IF NOT EXISTS log_meta (
		key   TEXT PRIMARY KEY,
		value TEXT NOT NULL
	)`,
}

// Migrate adds the usage log schema to a store's shmem.db. It runs inside
// the caller's transaction, which should hold the write lock, so the
// schema and its version mark commit together or not at all. It needs
// activity_log and retrievals with their ts_ms columns. Idempotent: a
// column already there is skipped (and a duplicate-column error, from a
// race the caller's lock should rule out, tolerated).
func Migrate(x DBTX) error {
	if err := addColumns(x, "activity_log", activityColumns); err != nil {
		return err
	}
	if err := addColumns(x, "retrievals", retrievalColumns); err != nil {
		return err
	}
	for _, stmt := range schemaStatements {
		if _, err := x.Exec(stmt); err != nil {
			return fmt.Errorf("usage log schema: %w", err)
		}
	}
	if err := addColumns(x, "hook_runs", hookRunColumns); err != nil {
		return err
	}
	// The version only rises: a newer binary's mark is kept.
	if _, err := x.Exec(`INSERT INTO log_meta(key, value) VALUES (?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value
		WHERE CAST(value AS INTEGER) < CAST(excluded.value AS INTEGER)`,
		usageSchemaKey, strconv.Itoa(LogSchemaVersion)); err != nil {
		return fmt.Errorf("usage log schema: %w", err)
	}
	return nil
}

// addColumns adds to table each of cols it lacks.
func addColumns(x DBTX, table string, cols []column) error {
	have, err := columnNames(x, table)
	if err != nil {
		return err
	}
	for _, c := range cols {
		if have[c.name] {
			continue
		}
		if _, err := x.Exec(`ALTER TABLE ` + table + ` ADD COLUMN ` + c.name + ` ` + c.decl); err != nil &&
			!strings.Contains(strings.ToLower(err.Error()), "duplicate column") {
			return fmt.Errorf("usage log schema: %s.%s: %w", table, c.name, err)
		}
	}
	return nil
}

func columnNames(x DBTX, table string) (map[string]bool, error) {
	rows, err := x.Query(`SELECT name FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, fmt.Errorf("usage log schema: %s: %w", table, err)
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return nil, err
		}
		out[n] = true
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("usage log schema: no table %s", table)
	}
	return out, rows.Err()
}

// UptakePendingSQL is the condition on an activity_log row that it is an
// ask waiting for an uptake verdict: it cited a fact, has a session, and
// has not been evaluated.
const UptakePendingSQL = `read_id IS NOT NULL AND event_type = 'ask' AND n_cited > 0 AND session_id <> '' AND uptake IS NULL`

// SchemaReady reports whether x's store has the usage log schema, by its
// version mark (one indexed read). False on any error, a missing log_meta
// included: callers then skip the write or report no usage.
func SchemaReady(x DBTX) bool { return schemaVersion(x) >= LogSchemaVersion }

// schemaVersion is x's usage log schema version, 0 when it has none or
// it cannot be read.
func schemaVersion(x DBTX) int {
	var v string
	if err := x.QueryRow(`SELECT value FROM log_meta WHERE key = ?`, usageSchemaKey).Scan(&v); err != nil {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}
