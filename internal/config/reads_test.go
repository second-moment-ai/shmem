package config

import (
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"testing"
	"time"
)

func resetReads(t *testing.T) {
	t.Helper()
	readsMu.Lock()
	saved := reads
	reads = map[string]os.FileInfo{}
	readsMu.Unlock()
	t.Cleanup(func() {
		readsMu.Lock()
		reads = saved
		readsMu.Unlock()
	})
}

func TestChangedReads(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	later := time.Now().Add(time.Minute)

	for _, tc := range []struct {
		name   string
		setup  func() string // creates the file as read; returns its path
		change func(path string)
		want   bool
	}{
		{"unchanged", func() string { return write("a", "x=1\n") }, func(string) {}, false},
		{"rewritten in place", func() string { return write("b", "x=1\n") }, func(p string) { write("b", "x=22\n") }, true},
		{"same size, new mtime", func() string { return write("c", "x=1\n") }, func(p string) {
			write("c", "x=2\n")
			os.Chtimes(p, later, later)
		}, true},
		{"renamed over", func() string { return write("d", "x=1\n") }, func(p string) {
			tmp := write("d.new", "x=1\n")
			os.Rename(tmp, p)
		}, true},
		{"removed", func() string { return write("e", "x=1\n") }, func(p string) { os.Remove(p) }, true},
		{"created after a missing read", func() string { return filepath.Join(dir, "f") }, func(p string) { write("f", "x=1\n") }, true},
		{"still missing", func() string { return filepath.Join(dir, "g") }, func(string) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetReads(t)
			path := tc.setup()
			RecordRead(path)
			tc.change(path)
			got := ChangedReads()
			if changed := len(got) == 1 && got[0] == path; changed != tc.want {
				t.Fatalf("ChangedReads() = %v, want changed=%v", got, tc.want)
			}
		})
	}
}

func TestRecordReadKeepsFirstStat(t *testing.T) {
	resetReads(t)
	path := filepath.Join(t.TempDir(), ".env")
	RecordRead(path) // missing when first read
	os.WriteFile(path, []byte("x=1\n"), 0o600)
	RecordRead(path) // a later read must not hide the change
	if got := ChangedReads(); !reflect.DeepEqual(got, []string{path}) {
		t.Fatalf("ChangedReads() = %v, want [%s]", got, path)
	}
}

func TestLoadShmemEnvRecordsItsFile(t *testing.T) {
	resetReads(t)
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	loadOnce = sync.Once{} // let this test load; later callers load afresh too
	t.Cleanup(func() { loadOnce = sync.Once{} })

	LoadShmemEnv()
	os.WriteFile(filepath.Join(root, ".env"), []byte("SHMEM_QA_PROVIDER=mock\n"), 0o600)
	if got := ChangedReads(); !reflect.DeepEqual(got, []string{filepath.Join(root, ".env")}) {
		t.Fatalf("ChangedReads() = %v, want the .env file", got)
	}
}
