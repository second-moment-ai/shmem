package projects

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func writeMarker(t *testing.T, dir, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, ".shmem"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".shmem", "project"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestReadMarker(t *testing.T) {
	for _, tc := range []struct {
		content string
		want    string
		ok      bool
	}{
		{"my-app\n", "my-app", true},
		{"  My_App  \n", "My_App", true}, // older hand-written names still work
		{"", "", false},
		{"../../../work/evil/rules", "", false},
		{"..", "", false},
		{"alice/team", "", false}, // another account's space is not a marker
		{`a\b`, "", false},
		{strings.Repeat("x", maxMarkerBytes+1), "", false},
		// A multi-line file is not a project name (GHSA-9ww8-fwh2-rh96).
		{"# created: 2026-11-02\n# public key: age1qq\nAGE-SECRET-KEY-1QPZ\n", "", false},
		{"my app\r\nsecond", "", false},
		{"tab\there", "", false},
		{"bell\x07", "", false},
	} {
		dir := t.TempDir()
		writeMarker(t, dir, tc.content)
		got, err := ReadMarker(dir)
		if ok := err == nil; got != tc.want || ok != tc.ok {
			t.Errorf("ReadMarker(%q) = %q, %v; want %q, %v", tc.content, got, ok, tc.want, tc.ok)
		}
	}
}

// A marker that is a symlink is refused, even to an ordinary file: a
// cloned repo could otherwise copy any file the user can read into the
// project name, which skips redaction and syncs (GHSA-9ww8-fwh2-rh96).
func TestReadMarkerRefusesSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges")
	}
	secret := filepath.Join(t.TempDir(), "keys.txt")
	os.WriteFile(secret, []byte("AGE-SECRET-KEY-1QPZRY9X8GF2TVDW0S3JN54KH\n"), 0o600)

	// .shmem/project -> secret, absolute and relative.
	for _, rel := range []bool{false, true} {
		dir := t.TempDir()
		os.MkdirAll(filepath.Join(dir, ".shmem"), 0o755)
		target := secret
		if rel {
			r, err := filepath.Rel(filepath.Join(dir, ".shmem"), secret)
			if err != nil {
				t.Fatal(err)
			}
			target = r
		}
		if err := os.Symlink(target, filepath.Join(dir, ".shmem", "project")); err != nil {
			t.Fatal(err)
		}
		got, err := ReadMarker(dir)
		if err == nil || errors.Is(err, ErrNoMarker) || got != "" {
			t.Errorf("relative=%v: got %q, %v; want a refusal", rel, got, err)
		}
		if err != nil && !strings.Contains(err.Error(), "symlink") {
			t.Errorf("relative=%v: error %q doesn't say why", rel, err)
		}
		if _, ok := findProjectFromDir(dir); ok {
			t.Errorf("relative=%v: walk accepted a symlinked marker", rel)
		}
	}

	// A symlink inside the repo is refused too: it could name a
	// gitignored secret such as .env.
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, ".env"), []byte("TOKEN=abc\n"), 0o600)
	os.MkdirAll(filepath.Join(dir, ".shmem"), 0o755)
	os.Symlink("../.env", filepath.Join(dir, ".shmem", "project"))
	if got, err := ReadMarker(dir); err == nil {
		t.Errorf("in-repo symlink accepted: %q", got)
	}
}

// A .shmem directory that is a symlink is refused: its project file
// would be a file outside the repo.
func TestReadMarkerRefusesSymlinkedDir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges")
	}
	elsewhere := t.TempDir()
	os.WriteFile(filepath.Join(elsewhere, "project"), []byte("token-value\n"), 0o600)
	dir := t.TempDir()
	if err := os.Symlink(elsewhere, filepath.Join(dir, ".shmem")); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadMarker(dir); err == nil || errors.Is(err, ErrNoMarker) {
		t.Errorf("got %q, %v; want a refusal", got, err)
	}
}

// The walk passes over a refused marker as if it were absent, and finds
// a good one further up.
func TestFindProjectFromDirSkipsRefusedMarker(t *testing.T) {
	top := t.TempDir()
	writeMarker(t, top, "outer\n")
	inner := filepath.Join(top, "repo")
	writeMarker(t, inner, "../../../elsewhere\n")
	cwd := filepath.Join(inner, "src")
	os.MkdirAll(cwd, 0o755)
	if got, ok := findProjectFromDir(cwd); !ok || got != "outer" {
		t.Errorf("findProjectFromDir = %q, %v; want outer", got, ok)
	}
}

// No marker and an empty marker both read as ErrNoMarker; a refused
// one reads as some other error, so callers can tell them apart.
func TestReadMarkerErrors(t *testing.T) {
	if _, err := ReadMarker(t.TempDir()); !errors.Is(err, ErrNoMarker) {
		t.Errorf("no marker: err = %v, want ErrNoMarker", err)
	}
	empty := t.TempDir()
	writeMarker(t, empty, "  \n")
	if _, err := ReadMarker(empty); !errors.Is(err, ErrNoMarker) {
		t.Errorf("empty marker: err = %v, want ErrNoMarker", err)
	}
	bad := t.TempDir()
	writeMarker(t, bad, "../x")
	if _, err := ReadMarker(bad); err == nil || errors.Is(err, ErrNoMarker) {
		t.Errorf("refused marker: err = %v, want a refusal", err)
	}
}
