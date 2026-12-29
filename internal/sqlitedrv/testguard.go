package sqlitedrv

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// TestInheritEnv, set to 1 (or another value strconv.ParseBool reads as
// true), lets a test open a store under the root its process started
// with. It is for a child process a test starts with an environment it
// prepared, and for running a test against a real store on purpose. Any
// other value, 0 and false included, leaves the refusal on.
const TestInheritEnv = "SHMEM_TEST_INHERIT_ROOT"

// What the process started with, read before any test changes it.
var (
	startHome, _ = os.UserHomeDir()
	startEnv     = []string{os.Getenv("SHMEM_ROOT"), os.Getenv("SHMEM_DB_PATH"), os.Getenv("SHMEM_TREE_PATH")}
)

// checkTestOpen returns an error when a test is about to open a database
// it did not set up: one under the default root, or under the root or
// database path, that the test process started with. A test that reaches
// one would read and write the store of whoever runs the suite, and
// opening it migrates it to the schema of the code under test. Outside
// tests it returns nil.
func checkTestOpen(dsn string) error {
	if !testing.Testing() {
		return nil
	}
	if allowed, _ := strconv.ParseBool(os.Getenv(TestInheritEnv)); allowed {
		return nil
	}
	path := dsnPath(dsn)
	if path == "" || !within(path, startDirs()) {
		return nil
	}
	return fmt.Errorf("sqlite: refusing to open %s in a test: it belongs to the shmem root this test run started with, not to one the test set up. "+
		"Set SHMEM_ROOT to a temporary directory in the test, or call testhome.Isolate in TestMain; %s=1 allows it",
		path, TestInheritEnv)
}

var startDirs = sync.OnceValue(func() []string { return dirsOf(startHome, startEnv) })

// dirsOf lists the directories a test process started with home and
// these root and database paths must not open a database in.
func dirsOf(home string, paths []string) []string {
	var dirs []string
	add := func(dir string) {
		dir = absClean(dir)
		dirs = append(dirs, dir)
		if real, err := filepath.EvalSymlinks(dir); err == nil && real != dir {
			dirs = append(dirs, real)
		}
	}
	if home != "" {
		add(filepath.Join(home, ".shmem"))
	}
	for _, p := range paths {
		if p != "" {
			add(p)
		}
	}
	return dirs
}

func within(path string, dirs []string) bool {
	path = absClean(path)
	for _, dir := range dirs {
		if path == dir || strings.HasPrefix(path, dir+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func absClean(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return filepath.Clean(path)
}

// dsnPath returns the database file dsn names, or "" for a database in
// memory.
func dsnPath(dsn string) string {
	path, _, _ := strings.Cut(dsn, "?")
	path = strings.TrimPrefix(path, "file:")
	if path == "" || strings.HasPrefix(path, ":memory:") {
		return ""
	}
	return path
}
