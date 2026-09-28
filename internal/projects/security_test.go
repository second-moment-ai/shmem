package projects

import (
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestSecurity_DeleteProjectRejectsSymlinks(t *testing.T) {
	// Set up isolated SHMEM_ROOT
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	// Create a real project
	realPath, err := CreateProject("real-project", "test")
	if err != nil {
		t.Fatalf("create real project: %v", err)
	}

	// Create a target directory that should NOT be deleted
	target := filepath.Join(root, "precious-data")
	if err := os.MkdirAll(target, 0700); err != nil {
		t.Fatalf("create target: %v", err)
	}
	os.WriteFile(filepath.Join(target, "important.txt"), []byte("do not delete"), 0600)

	// Create a symlink in the projects directory pointing to target
	symlinkPath := filepath.Join(filepath.Dir(realPath), "symlink-project")
	if err := os.Symlink(target, symlinkPath); err != nil {
		t.Fatalf("create symlink: %v", err)
	}

	// Attempt to delete the symlink project
	err = DeleteProject("symlink-project")
	if err == nil {
		t.Fatal("DeleteProject should refuse to delete symlink project")
	}

	// Verify the target directory still exists
	if _, err := os.Stat(target); os.IsNotExist(err) {
		t.Fatal("target directory was deleted through symlink!")
	}

	// Verify the important file still exists
	if _, err := os.Stat(filepath.Join(target, "important.txt")); os.IsNotExist(err) {
		t.Fatal("target file was deleted through symlink!")
	}
}

func TestSecurity_ConcurrentCreateProjectRace(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	const goroutines = 10
	var wg sync.WaitGroup
	results := make([]error, goroutines)

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			_, err := CreateProject("race-test", "concurrent creation test")
			results[idx] = err
		}(i)
	}
	wg.Wait()

	successes := 0
	alreadyExists := 0
	for _, err := range results {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrAlreadyExists) {
			alreadyExists++
		} else {
			t.Errorf("unexpected error: %v", err)
		}
	}

	if successes != 1 {
		t.Errorf("expected exactly 1 success, got %d (alreadyExists=%d)", successes, alreadyExists)
	}
	if alreadyExists != goroutines-1 {
		t.Errorf("expected %d ErrAlreadyExists, got %d", goroutines-1, alreadyExists)
	}

	// Verify project exists exactly once
	path, err := GetProjectPath("race-test")
	if err != nil {
		t.Fatalf("get project path: %v", err)
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		t.Fatal("project directory should exist")
	}
}

func TestSecurity_ProjectDirectoryPermissions(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)

	path, err := CreateProject("perms-test", "permissions test")
	if err != nil {
		t.Fatalf("create project: %v", err)
	}

	// Check project directory
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat project dir: %v", err)
	}
	mode := info.Mode().Perm()
	if mode&0077 != 0 {
		t.Errorf("project dir permissions = %o, want no group/other access (0700)", mode)
	}

	// Note: in the unified-memory model, CreateProject no longer creates
	// a per-project facts/ subdirectory — fact storage lives at the
	// unified DB path (~/.shmem/db/), not under per-project dirs.

	// Check db.json file
	dbPath := filepath.Join(path, "db.json")
	dbInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatalf("stat db.json: %v", err)
	}
	dbMode := dbInfo.Mode().Perm()
	if dbMode&0077 != 0 {
		t.Errorf("db.json permissions = %o, want no group/other access (0600)", dbMode)
	}
}
