package cli

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/migrate"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A root as an older version left it: a store stamped with the older
// schema version, and a share log in shares.db.
func olderRoot(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	st, err := store.Open(filepath.Join(root, "db", "facts"))
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Add(types.Fact{ID: "kept", Content: "from before", Source: types.SourceUser, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	st.Close()
	setSchemaVersion(t, filepath.Join(root, "db", "facts", "shmem.db"), 4)
	raw, err := sql.Open("sqlite", filepath.Join(root, "shares.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	for _, stmt := range []string{
		`CREATE TABLE share_log (id TEXT PRIMARY KEY, ts TEXT NOT NULL, actor_user TEXT NOT NULL DEFAULT '', actor_agent TEXT NOT NULL DEFAULT '',
			action TEXT NOT NULL, unit TEXT NOT NULL, selector TEXT NOT NULL, target TEXT NOT NULL DEFAULT '',
			source_ids TEXT NOT NULL DEFAULT '', refs TEXT NOT NULL DEFAULT '', note TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO share_log (id, ts, action, unit, selector) VALUES ('e1', '2026-01-02T03:04:05Z', 'publish', 'fact', 'kept')`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := raw.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range olderFiles {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// machineFiles are the ones of olderFiles no version moves: what belongs
// to this machine alone, and the root's groups.
var machineFiles = map[string]bool{".sync/state.json": true, "agents.json": true, "groups.json": true}

// Settings and state files as an older version left them: the account's,
// the root's groups, and two of the machine's own.
var olderFiles = map[string]string{
	"share-rules.yml":                 "# my rules\nrules: []\n",
	".sync/state.json":                `{"remote_url":"https://example.invalid/mcp"}`,
	"agents.json":                     `{"seen":{}}` + "\n",
	"groups.json":                     `{"groups":{}}` + "\n",
	"projects/team/.permissions.json": `{"owner":"me","grants":[{"group":"me/crew","perms":"r"}]}` + "\n",
}

func setSchemaVersion(t *testing.T, path string, v int) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
		t.Fatal(err)
	}
}

func schemaVersion(t *testing.T, path string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func shareLogIDs(t *testing.T) []string {
	t.Helper()
	l, err := shares.OpenAt(projects.ActiveLocation())
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	entries, err := l.List(shares.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, e := range entries {
		ids = append(ids, e.ID)
	}
	return ids
}

func TestRunMigrate(t *testing.T) {
	root := olderRoot(t)
	loc := projects.ActiveLocation()

	var out bytes.Buffer
	if err := migrate.Run(&out, loc, false); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"brought the database up to date", "imported the share log"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("output %q does not say it %s", out.String(), want)
		}
	}
	storeFile := filepath.Join(root, "db", "facts", "shmem.db")
	if got := schemaVersion(t, storeFile); got != store.CurrentSchemaVersion {
		t.Errorf("store schema version = %d, want %d", got, store.CurrentSchemaVersion)
	}
	if !store.IsTombstone(filepath.Join(root, "shares.db")) {
		t.Error("shares.db should be a tombstone an older shmem refuses")
	}
	if got := shareLogIDs(t); len(got) != 1 {
		t.Errorf("share log after migrating = %v; want the one entry", got)
	}
	if !strings.Contains(out.String(), "imported 2 settings and state files") {
		t.Errorf("output %q does not count the settings and state files", out.String())
	}
	for name, content := range olderFiles {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		switch {
		case machineFiles[name] && (err != nil || string(data) != content):
			t.Errorf("%s after migrating = %q, %v; want it left as it was", name, data, err)
		case !machineFiles[name] && err == nil:
			t.Errorf("%s is still in place after migrating", name)
		}
	}
	for _, name := range []string{"local.db", "groups.db"} {
		if _, err := os.Stat(filepath.Join(root, name)); err == nil {
			t.Errorf("migrating made a %s", name)
		}
	}
	if pp, err := permissions.LoadProjectPermissions(filepath.Join(root, "projects", "team")); err != nil || pp == nil || len(pp.Grants) != 1 {
		t.Errorf("team grants after migrating = %+v, %v; want the one grant", pp, err)
	}
	if doc, err := staging.ReadRules(root); err != nil || doc.Content != olderFiles["share-rules.yml"] {
		t.Errorf("share rules after migrating = %q, %v", doc.Content, err)
	}

	// Again: nothing to do, and --quiet says nothing.
	out.Reset()
	if err := migrate.Run(&out, loc, true); err != nil {
		t.Fatal(err)
	}
	if out.Len() != 0 {
		t.Errorf("second run with --quiet printed %q", out.String())
	}
}

// --revert hands the root back to the older version: its files hold
// everything, including what was written since the migration, and the
// build that reverted leaves the store alone until asked to migrate.
func TestRunMigrateRevert(t *testing.T) {
	store.SetBinaryVersion("v1.2.3")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := olderRoot(t)
	loc := projects.ActiveLocation()
	if err := migrate.Run(io.Discard, loc, false); err != nil {
		t.Fatal(err)
	}
	// Written after the migration, to each store.
	l, err := shares.OpenAt(loc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Append(shares.Entry{ID: "e2", Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "kept", Target: "team"}); err != nil {
		t.Fatal(err)
	}
	l.Close()
	// The queue of unsent writes is a file of its own in every version.
	q, err := pending.OpenAt(loc)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := q.Append(types.Fact{ID: "queued", DedupKey: "queued-key", Content: "not sent yet", Source: types.SourceUser, Timestamp: time.Now()}); err != nil {
		t.Fatal(err)
	}
	q.Close()

	rules, err := staging.ReadRules(root)
	if err != nil {
		t.Fatal(err)
	}
	const newRules = "# changed since\nrules: []\n"
	if _, err := staging.WriteRules(root, newRules, rules.Version); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	if err := migrate.Revert(&out, loc); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"share-rules.yml":                 newRules,
		".sync/state.json":                olderFiles[".sync/state.json"],
		"agents.json":                     olderFiles["agents.json"],
		"groups.json":                     olderFiles["groups.json"],
		"projects/team/.permissions.json": olderFiles["projects/team/.permissions.json"],
	} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil || string(data) != want {
			t.Errorf("%s after revert = %q, %v; want %q", name, data, err, want)
		}
	}
	if !strings.Contains(out.String(), "the share log") {
		t.Errorf("output = %q", out.String())
	}

	// What the older version reads.
	storeFile := filepath.Join(root, "db", "facts", "shmem.db")
	if got := schemaVersion(t, storeFile); got != 4 {
		t.Errorf("store schema version after revert = %d, want 4", got)
	}
	if got := schemaVersion(t, filepath.Join(root, "shares.db")); got != 1 {
		t.Errorf("shares.db schema version = %d, want 1", got)
	}
	if got := countRows(t, filepath.Join(root, "shares.db"), "share_log"); got != 2 {
		t.Errorf("shares.db rows = %d, want the imported entry and the later one", got)
	}
	if got := countRows(t, filepath.Join(root, "pending", "queue.db"), "queue"); got != 1 {
		t.Errorf("pending/queue.db rows = %d, want the queued write left where it was", got)
	}
	if got := countRows(t, storeFile, "sqlite_master WHERE name IN ('share_log', 'staging_items', 'legacy_imports', 'state')"); got != 0 {
		t.Errorf("%d imported tables left in the store", got)
	}

	// This build refuses it, whichever store is opened.
	if _, err := store.Open(filepath.Dir(storeFile)); !errors.Is(err, store.ErrReverted) {
		t.Errorf("fact store open after revert: %v, want ErrReverted", err)
	}
	if _, err := shares.OpenAt(loc); !errors.Is(err, store.ErrReverted) {
		t.Errorf("ledger open after revert: %v, want ErrReverted", err)
	}
	if got := countRows(t, filepath.Join(root, "shares.db"), "share_log"); got != 2 {
		t.Errorf("shares.db rows after refused opens = %d, want 2", got)
	}

	// A second revert has nothing to do.
	out.Reset()
	if err := migrate.Revert(&out, loc); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to revert") {
		t.Errorf("second revert printed %q", out.String())
	}

	// Asking for the migration brings everything back.
	out.Reset()
	if err := migrate.Run(&out, loc, false); err != nil {
		t.Fatal(err)
	}
	if got := shareLogIDs(t); len(got) != 2 {
		t.Errorf("share log after migrating again = %v, want both entries", got)
	}
	if doc, err := staging.ReadRules(root); err != nil || doc.Content != newRules {
		t.Errorf("share rules after migrating again = %q, %v", doc.Content, err)
	}
	q, err = pending.OpenAt(loc)
	if err != nil {
		t.Fatal(err)
	}
	keys, err := q.Keys()
	q.Close()
	if err != nil || len(keys) != 1 {
		t.Errorf("queue after migrating again = %v, %v; want the queued write", keys, err)
	}
	st, err := store.Open(filepath.Dir(storeFile))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

// An upgrade made after a revert is a newer release: it migrates without
// being asked.
func TestRevertedStoreMigratesOnANewerBuild(t *testing.T) {
	store.SetBinaryVersion("v1.2.3")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := olderRoot(t)
	loc := projects.ActiveLocation()
	if err := migrate.Run(io.Discard, loc, false); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Revert(io.Discard, loc); err != nil {
		t.Fatal(err)
	}

	store.SetBinaryVersion("v1.2.4")
	if got := shareLogIDs(t); len(got) != 1 {
		t.Errorf("share log on the newer build = %v, want the one entry", got)
	}
	if got := schemaVersion(t, filepath.Join(root, "db", "facts", "shmem.db")); got != store.CurrentSchemaVersion {
		t.Errorf("store schema version = %d, want %d", got, store.CurrentSchemaVersion)
	}
}

// A build older than the one that reverted is not an upgrade: a process
// of it that is still running leaves the store to the older layout.
func TestRevertedStoreIsRefusedByAnOlderBuild(t *testing.T) {
	store.SetBinaryVersion("v1.2.4")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := olderRoot(t)
	loc := projects.ActiveLocation()
	if err := migrate.Run(io.Discard, loc, false); err != nil {
		t.Fatal(err)
	}
	if err := migrate.Revert(io.Discard, loc); err != nil {
		t.Fatal(err)
	}

	for _, v := range []string{"v1.2.3", "dev", ""} {
		store.SetBinaryVersion(v)
		if _, err := shares.OpenAt(loc); !errors.Is(err, store.ErrReverted) {
			t.Errorf("build %q opening the share log: err = %v, want ErrReverted", v, err)
		}
	}
	if got := schemaVersion(t, filepath.Join(root, "db", "facts", "shmem.db")); got != 4 {
		t.Errorf("store schema version = %d, want 4", got)
	}
	if store.IsTombstone(filepath.Join(root, "shares.db")) {
		t.Error("shares.db is no longer the older version's file")
	}
}

// The mark goes on before the first table is written back, so a process
// that opens a side store during the revert cannot bring a file just
// written back in again.
func TestRevertRefusesSideStoresWhileItRuns(t *testing.T) {
	store.SetBinaryVersion("v1.2.3")
	t.Cleanup(func() { store.SetBinaryVersion("") })
	root := olderRoot(t)
	loc := projects.ActiveLocation()
	if err := migrate.Run(io.Discard, loc, false); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "db", "facts")
	if err := store.BeginRevert(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := shares.OpenAt(loc); !errors.Is(err, store.ErrReverted) {
		t.Errorf("share log during a revert: err = %v, want ErrReverted", err)
	}
	// The revert, run again, finishes from the mark.
	var out bytes.Buffer
	if err := migrate.Revert(&out, loc); err != nil {
		t.Fatal(err)
	}
	if got := schemaVersion(t, filepath.Join(dir, "shmem.db")); got != 4 {
		t.Errorf("store schema version = %d, want 4; output: %s", got, out.String())
	}
	if got := countRows(t, filepath.Join(root, "shares.db"), "share_log"); got != 1 {
		t.Errorf("shares.db rows = %d, want 1", got)
	}
}

// SHMEM_DB_PATH moves the facts, not the account's own tables: the share
// log stays in the root's database, and the root's shares.db is not
// brought into whatever database the variable names.
func TestShareLogStaysInTheRootUnderDBPathOverride(t *testing.T) {
	root := olderRoot(t)
	elsewhere := filepath.Join(t.TempDir(), "corpus")
	st, err := store.Open(filepath.Join(elsewhere, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	t.Setenv("SHMEM_DB_PATH", elsewhere)
	loc := projects.ActiveLocation()
	if !loc.FactsElsewhere() {
		t.Fatalf("location %+v does not have its facts elsewhere", loc)
	}
	if err := migrate.Run(io.Discard, loc, false); err != nil {
		t.Fatal(err)
	}
	if got := countRows(t, filepath.Join(root, "db", "facts", "shmem.db"), "share_log"); got != 1 {
		t.Errorf("share log rows in the root's database = %d, want 1", got)
	}
	if got := countRows(t, filepath.Join(elsewhere, "facts", "shmem.db"), "sqlite_master WHERE name = 'share_log'"); got != 0 {
		t.Error("the share log was created in the SHMEM_DB_PATH database")
	}
}

// A root whose facts have always been elsewhere has no database of its
// own, but its share log still comes in: the root gets one to hold it.
func TestRunMigrate_SideFilesWithoutARootStore(t *testing.T) {
	root := olderRoot(t)
	if err := os.RemoveAll(filepath.Join(root, "db")); err != nil {
		t.Fatal(err)
	}
	elsewhere := filepath.Join(t.TempDir(), "corpus")
	st, err := store.Open(filepath.Join(elsewhere, "facts"))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	t.Setenv("SHMEM_DB_PATH", elsewhere)
	var out bytes.Buffer
	if err := migrate.Run(&out, projects.ActiveLocation(), false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "imported the share log") {
		t.Errorf("output = %q; want the share log imported", out.String())
	}
	if got := countRows(t, filepath.Join(root, "db", "facts", "shmem.db"), "share_log"); got != 1 {
		t.Errorf("share log rows in the root's database = %d, want 1", got)
	}
}

func countRows(t *testing.T, path, from string) int {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow("SELECT count(*) FROM " + from).Scan(&n); err != nil {
		t.Fatalf("count %s in %s: %v", from, path, err)
	}
	return n
}

func TestRunMigrate_NoStore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	var out bytes.Buffer
	if err := migrate.Run(&out, projects.ActiveLocation(), false); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to migrate") {
		t.Errorf("output = %q", out.String())
	}
	if _, err := os.Stat(filepath.Join(root, "db")); err == nil {
		t.Error("migrate created a database where there was none")
	}
	out.Reset()
	if err := migrate.Revert(&out, projects.ActiveLocation()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "nothing to revert") {
		t.Errorf("output = %q", out.String())
	}
}

// A root with no memory store, as a server's is, has nothing to migrate
// or hand back: its groups stay in groups.json.
func TestRunMigrate_RootWithoutAStore(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("SHMEM_DB_PATH", "")
	t.Setenv("SHMEM_TREE_PATH", "")
	const groups = `{"groups":{"alice/crew":{"owner":"alice","members":["alice"]}}}` + "\n"
	file := filepath.Join(root, "groups.json")
	if err := os.WriteFile(file, []byte(groups), 0600); err != nil {
		t.Fatal(err)
	}
	if err := permissions.CreateGroup(root, "bob", "pals"); err != nil {
		t.Fatal(err)
	}
	for _, run := range []func(*bytes.Buffer) error{
		func(out *bytes.Buffer) error { return migrate.Run(out, projects.ActiveLocation(), false) },
		func(out *bytes.Buffer) error { return migrate.Revert(out, projects.ActiveLocation()) },
	} {
		var out bytes.Buffer
		if err := run(&out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.String(), "nothing to") {
			t.Errorf("output = %q; want nothing to do", out.String())
		}
		data, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(data), "bob/pals") || !strings.Contains(string(data), "alice/crew") {
			t.Errorf("groups.json = %q, %v; want both groups", data, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "db")); err == nil {
		t.Error("a memory store was created in a root that has none")
	}
}
