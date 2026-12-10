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
	} {
		dir := t.TempDir()
		writeMarker(t, dir, tc.content)
		got, err := ReadMarker(dir)
		if ok := err == nil; got != tc.want || ok != tc.ok {
			t.Errorf("ReadMarker(%q) = %q, %v; want %q, %v", tc.content, got, ok, tc.want, tc.ok)
		}
	}
}

// A marker linked to an ordinary file still works.
func TestReadMarkerFollowsLinkToRegularFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges")
	}
	dir := t.TempDir()
	target := filepath.Join(t.TempDir(), "name")
	os.WriteFile(target, []byte("shared-name\n"), 0o644)
	os.MkdirAll(filepath.Join(dir, ".shmem"), 0o755)
	os.Symlink(target, filepath.Join(dir, ".shmem", "project"))
	if got, err := ReadMarker(dir); err != nil || got != "shared-name" {
		t.Errorf("got %q, %v", got, err)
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
