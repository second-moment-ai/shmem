package indexjob_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/indexjob/indexjobtest"
)

// storeWithStamp makes a store directory holding the reminder stamp an
// earlier version kept, and returns its path.
func storeWithStamp(t *testing.T) string {
	t.Helper()
	dbPath := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dbPath, "facts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dbPath, "facts", indexjob.RemindStamp), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return dbPath
}

func stampLeft(dbPath string) bool {
	_, err := os.Stat(filepath.Join(dbPath, "facts", indexjob.RemindStamp))
	return err == nil
}

// Removal takes the job for the store and the store's reminder stamp.
func TestRemove_JobAndStamp(t *testing.T) {
	indexjobtest.Fake(t)
	dbPath := storeWithStamp(t)
	indexjobtest.WriteLegacy(t, dbPath)
	if !indexjob.Installed(dbPath) {
		t.Fatal("the job an earlier version installed is not recognized")
	}
	indexjob.Remove(dbPath)
	if left := indexjobtest.Left(); len(left) != 0 {
		t.Errorf("job left: %v", left)
	}
	if stampLeft(dbPath) {
		t.Error("reminder stamp left")
	}
}

// A job for one store stays when another store's build finishes; that
// store's own stamp goes.
func TestRemove_OtherStoreKept(t *testing.T) {
	_, cmds := indexjobtest.Fake(t)
	dbPath := t.TempDir()
	indexjobtest.WriteLegacy(t, dbPath)
	other := storeWithStamp(t)
	indexjob.Remove(other)
	if !indexjob.Installed(dbPath) {
		t.Error("another store's build removed the job")
	}
	if len(*cmds) != 0 {
		t.Errorf("ran %q for another store's job", *cmds)
	}
	if stampLeft(other) {
		t.Error("reminder stamp left")
	}
}

// With no job installed, removal runs nothing, and still takes the stamp.
func TestRemove_NoneInstalled(t *testing.T) {
	_, cmds := indexjobtest.Fake(t)
	dbPath := storeWithStamp(t)
	indexjob.Remove(dbPath)
	if len(*cmds) != 0 {
		t.Errorf("ran %q with no job installed", *cmds)
	}
	if stampLeft(dbPath) {
		t.Error("reminder stamp left")
	}
}

// A job names its store by absolute path, the default store too, so one
// root's default store is not taken for another's, and a relative path
// matches the job for its absolute one.
func TestIsFor(t *testing.T) {
	def := filepath.Join(t.TempDir(), "db")
	content := indexjob.EnvEntry("SHMEM_DB_PATH", def)
	if !indexjob.IsFor(content, def) {
		t.Error("a job doesn't match its own store")
	}
	if indexjob.IsFor(content, filepath.Join(t.TempDir(), "db")) {
		t.Error("a job for one root's default store matched another's")
	}
	t.Chdir(t.TempDir())
	abs, _ := filepath.Abs("mystore")
	if !indexjob.IsFor(indexjob.EnvEntry("SHMEM_DB_PATH", abs), "mystore") {
		t.Error("a relative path doesn't match its own job")
	}
}
