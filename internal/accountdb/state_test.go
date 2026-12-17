package accountdb

import (
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
)

func put(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, loc storeloc.Location, name string) (string, bool) {
	t.Helper()
	data, ok, err := ReadState(loc, name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(data), ok
}

func makeStore(t *testing.T, loc storeloc.Location) {
	t.Helper()
	st, err := store.Open(filepath.Dir(loc.StoreFile()))
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
}

// A read does not create a database: with none, the older file is read
// where it is and left there.
func TestReadStateWithoutADatabaseReadsTheFile(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	if _, ok := read(t, loc, "settings.json"); ok {
		t.Error("state reported where there is none")
	}
	put(t, filepath.Join(root, "settings.json"), "from-file")
	if got, ok := read(t, loc, "settings.json"); !ok || got != "from-file" {
		t.Errorf("read = %q, %v; want the file", got, ok)
	}
	if _, err := os.Stat(loc.StoreFile()); err == nil {
		t.Error("a read created the account database")
	}
	if _, err := os.Stat(filepath.Join(root, "settings.json")); err != nil {
		t.Error("the file was moved though nothing imported it")
	}
}

// The older file comes in on the first read, is set aside, and is
// ignored if it appears again.
func TestReadStateImportsTheOlderFileOnce(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	makeStore(t, loc)
	file := filepath.Join(root, "dir", "state.json")
	put(t, file, "old")

	if got, ok := read(t, loc, "dir/state.json"); !ok || got != "old" {
		t.Fatalf("first read = %q, %v; want the file's content", got, ok)
	}
	if _, err := os.Stat(file); err == nil {
		t.Error("the imported file is still in place")
	}
	if _, err := os.Stat(filepath.Join(root, "legacy", "dir", "state.json")); err != nil {
		t.Errorf("the imported file should be kept in legacy/: %v", err)
	}

	if err := WriteState(loc, "dir/state.json", []byte("new")); err != nil {
		t.Fatal(err)
	}
	put(t, file, "came-back")
	if got, _ := read(t, loc, "dir/state.json"); got != "new" {
		t.Errorf("read = %q; a file that reappeared replaced the state", got)
	}

	// Deleted state stays deleted, whatever is on disk.
	if err := DeleteState(loc, "dir/state.json"); err != nil {
		t.Fatal(err)
	}
	put(t, file, "again")
	if got, ok := read(t, loc, "dir/state.json"); ok {
		t.Errorf("deleted state read as %q", got)
	}
}

// A write supersedes an older file that was never read.
func TestWriteStateRetiresTheOlderFile(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	put(t, filepath.Join(root, "list.json"), "old")
	if err := WriteState(loc, "list.json", []byte("new")); err != nil {
		t.Fatal(err)
	}
	if got, _ := read(t, loc, "list.json"); got != "new" {
		t.Errorf("read = %q, want the written state", got)
	}
	if _, err := os.Stat(filepath.Join(root, "list.json")); err == nil {
		t.Error("the superseded file is still in place")
	}
}

// State named for the fact database directory follows SHMEM_DB_PATH.
func TestStateInTheDatabaseDirectory(t *testing.T) {
	root, dbPath := t.TempDir(), t.TempDir()
	loc := storeloc.Location{Root: root, DBPath: dbPath}
	makeStore(t, loc)
	put(t, filepath.Join(dbPath, "db.json"), "meta")
	if got, ok := read(t, loc, StoreMetaState); !ok || got != "meta" {
		t.Fatalf("read = %q, %v; want db.json from the database directory", got, ok)
	}
	if _, err := RevertState(loc); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(dbPath, "db.json")); err != nil || string(data) != "meta" {
		t.Errorf("db.json after revert = %q, %v; want it back in the database directory", data, err)
	}
}

// RevertState puts every row back in its file and leaves no table; the
// files then come in again.
func TestRevertStateWritesTheFilesBack(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	for name, content := range map[string]string{"a.json": "A", "dir/b.yml": "B"} {
		if err := WriteState(loc, name, []byte(content)); err != nil {
			t.Fatal(err)
		}
	}
	names, err := RevertState(loc)
	if err != nil || len(names) != 2 {
		t.Fatalf("revert = %v, %v; want both names", names, err)
	}
	for name, content := range map[string]string{"a.json": "A", "dir/b.yml": "B"} {
		data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name)))
		if err != nil || string(data) != content {
			t.Errorf("%s = %q, %v; want %q", name, data, err, content)
		}
		if fi, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err == nil && fi.Mode().Perm() != 0600 {
			t.Errorf("%s mode = %v, want 0600", name, fi.Mode().Perm())
		}
	}
	if again, err := RevertState(loc); err != nil || len(again) != 0 {
		t.Errorf("second revert = %v, %v; want nothing", again, err)
	}
	if got, ok := read(t, loc, "a.json"); !ok || got != "A" {
		t.Errorf("read after revert = %q, %v; want the file", got, ok)
	}
}

// With the facts in another database (SHMEM_DB_PATH), the account's
// state stays in the root's own database; only the fact store's own
// state goes with the facts.
func TestStateWithFactsElsewhere(t *testing.T) {
	root := t.TempDir()
	elsewhere := filepath.Join(t.TempDir(), "corpus")
	loc := storeloc.Location{Root: root, DBPath: elsewhere}
	if err := WriteState(loc, "share-rules.yml", []byte("rules")); err != nil {
		t.Fatal(err)
	}
	if err := WriteState(loc, StoreMetaState, []byte("meta")); err != nil {
		t.Fatal(err)
	}
	count := func(file, name string) int {
		t.Helper()
		db, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		var n int
		if err := db.QueryRow(`SELECT count(*) FROM state WHERE name = ?`, name).Scan(&n); err != nil && !noSuchTable(err) {
			t.Fatal(err)
		}
		return n
	}
	own := filepath.Join(root, "db", "facts", "shmem.db")
	facts := filepath.Join(elsewhere, "facts", "shmem.db")
	if count(own, "share-rules.yml") != 1 || count(facts, "share-rules.yml") != 0 {
		t.Error("the account's state is not in the root's own database alone")
	}
	if count(facts, StoreMetaState) != 1 || count(own, StoreMetaState) != 0 {
		t.Error("the fact store's state is not in the database that holds the facts alone")
	}
	for name, want := range map[string]string{"share-rules.yml": "rules", StoreMetaState: "meta"} {
		got, ok, err := ReadState(loc, name)
		if err != nil || !ok || string(got) != want {
			t.Errorf("ReadState(%s) = %q, %v, %v; want %q", name, got, ok, err, want)
		}
	}
	wrote, err := RevertState(loc)
	if err != nil || len(wrote) != 2 {
		t.Fatalf("RevertState = %v, %v; want both names", wrote, err)
	}
	if data, _ := os.ReadFile(filepath.Join(elsewhere, "db.json")); string(data) != "meta" {
		t.Errorf("db.json beside the facts = %q, want it written back", data)
	}
	if data, _ := os.ReadFile(filepath.Join(root, "share-rules.yml")); string(data) != "rules" {
		t.Errorf("share-rules.yml in the root = %q, want it written back", data)
	}
}

// A file an older release left that cannot be read is an error, not
// "no state", and stays where it is.
func TestImportState_UnreadableFileIsAnError(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root reads any file")
	}
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	if err := WriteState(loc, "other", []byte("x")); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "local-only.json")
	put(t, file, `{"projects":["kept"]}`)
	if err := os.Chmod(file, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(file, 0600) })
	if _, ok, err := ReadState(loc, "local-only.json"); err == nil || ok {
		t.Errorf("ReadState of an unreadable file = %v, %v; want an error", ok, err)
	}
	if _, err := os.Lstat(file); err != nil {
		t.Errorf("the unreadable file was moved: %v", err)
	}
	if err := os.Chmod(file, 0600); err != nil {
		t.Fatal(err)
	}
	if got, ok := read(t, loc, "local-only.json"); !ok || got != `{"projects":["kept"]}` {
		t.Errorf("once readable = %q, %v; want the file's content", got, ok)
	}
}

// When another process brought the file in between a reader finding no
// row and looking for the file, the reader gets the row, not "no state".
func TestImportStateSeesAnotherProcessesImport(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	makeStore(t, loc)
	// As the other process left things: the row written, the file gone.
	if err := WriteState(loc, "rules.yml", []byte("imported")); err != nil {
		t.Fatal(err)
	}
	db, err := openState(loc, "rules.yml")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	data, ok, brought, err := importState(db, loc, "rules.yml")
	if err != nil || !ok || brought || string(data) != "imported" {
		t.Fatalf("importState = %q, %v, %v, %v; want the row the other import wrote", data, ok, brought, err)
	}
}

// A fact store's own state goes back beside the database it was read
// from, whatever SHMEM_DB_PATH says when the revert runs.
func TestRevertStatePutsStoreStateBesideItsDatabase(t *testing.T) {
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	if err := WriteState(loc, StoreMetaState, []byte("root-meta")); err != nil {
		t.Fatal(err)
	}
	// SHMEM_DB_PATH set afterwards, to a store with no state of its own.
	elsewhere := filepath.Join(t.TempDir(), "corpus")
	later := storeloc.Location{Root: root, DBPath: elsewhere}
	if _, err := RevertState(later); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(filepath.Join(root, "db", "db.json")); err != nil || string(data) != "root-meta" {
		t.Errorf("<root>/db/db.json = %q, %v; want the root store's state", data, err)
	}
	if _, err := os.Stat(filepath.Join(elsewhere, "db.json")); err == nil {
		t.Error("the root store's state was written into the other store's directory")
	}
}

// A database that cannot be written keeps its older file as the state.
func TestReadStateFromAReadOnlyDatabase(t *testing.T) {
	if runtime.GOOS == "windows" || os.Getuid() == 0 {
		t.Skip("needs file modes that bind")
	}
	root := t.TempDir()
	loc := storeloc.Location{Root: root}
	makeStore(t, loc)
	put(t, filepath.Join(root, "db", "db.json"), "meta")
	dir := filepath.Dir(loc.StoreFile())
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		os.Chmod(filepath.Join(dir, e.Name()), 0400)
	}
	os.Chmod(dir, 0500)
	t.Cleanup(func() { os.Chmod(dir, 0700) })
	got, ok, err := ReadState(loc, StoreMetaState)
	if err != nil || !ok || string(got) != "meta" {
		t.Fatalf("read = %q, %v, %v; want the file, read where it is", got, ok, err)
	}
	if _, err := os.Stat(filepath.Join(root, "db", "db.json")); err != nil {
		t.Error("the file was set aside though nothing imported it")
	}
}
