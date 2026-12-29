package sqlitedrv

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestDSNPath(t *testing.T) {
	for dsn, want := range map[string]string{
		"/data/shmem.db":                         "/data/shmem.db",
		"file:/data/shmem.db?mode=ro":            "/data/shmem.db",
		"/data/shmem.db?_pragma=busy_timeout(5)": "/data/shmem.db",
		"file::memory:?cache=shared":             "",
		":memory:":                               "",
		"":                                       "",
	} {
		if got := dsnPath(dsn); got != want {
			t.Errorf("dsnPath(%q) = %q, want %q", dsn, got, want)
		}
	}
}

// startedWith makes the guard behave as if the test process had started
// with this home directory and these root and database paths.
func startedWith(t *testing.T, home string, paths ...string) {
	t.Helper()
	prev := startDirs
	startDirs = func() []string { return dirsOf(home, paths) }
	t.Cleanup(func() { startDirs = prev })
	t.Setenv(TestInheritEnv, "")
}

// A test must not be able to open the store of whoever runs the suite,
// however it came by the path.
func TestOpenRefusesTheStoreTheRunStartedWith(t *testing.T) {
	home, root, dbPath := t.TempDir(), t.TempDir(), t.TempDir()
	startedWith(t, home, root, dbPath)

	ping := func(dsn string) error {
		t.Helper()
		db, err := sql.Open(DriverName, dsn)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		return db.Ping()
	}
	for _, path := range []string{
		filepath.Join(home, ".shmem", "db", "facts", "shmem.db"),
		filepath.Join(root, "db", "facts", "shmem.db"),
		filepath.Join(dbPath, "facts", "shmem.db"),
	} {
		for _, dsn := range []string{path, "file:" + path + "?mode=ro&_pragma=busy_timeout(5000)"} {
			err := ping(dsn)
			if err == nil || !strings.Contains(err.Error(), "refusing to open") || !strings.Contains(err.Error(), TestInheritEnv) {
				t.Errorf("open %s: %v, want a refusal that names %s", dsn, err, TestInheritEnv)
			}
		}
	}
	if matches, _ := filepath.Glob(filepath.Join(root, "*")); len(matches) != 0 {
		t.Errorf("a refused open created %v", matches)
	}

	// A database the test made, or one elsewhere under the home
	// directory, opens as before.
	for _, path := range []string{
		filepath.Join(t.TempDir(), "own.db"),
		filepath.Join(home, "notes.db"),
	} {
		if err := ping(path); err != nil {
			t.Errorf("open %s: %v", path, err)
		}
	}

	// Only a true value lifts the refusal: 0 or false must not turn the
	// guard off for someone who set it to keep it on.
	for _, off := range []string{"0", "false", "no"} {
		t.Setenv(TestInheritEnv, off)
		if err := ping(filepath.Join(dbPath, "refused.db")); err == nil {
			t.Errorf("open with %s=%s succeeded, want a refusal", TestInheritEnv, off)
		}
	}
	for _, on := range []string{"1", "true"} {
		t.Setenv(TestInheritEnv, on)
		if err := ping(filepath.Join(dbPath, "allowed.db")); err != nil {
			t.Errorf("open with %s=%s: %v", TestInheritEnv, on, err)
		}
	}
}
