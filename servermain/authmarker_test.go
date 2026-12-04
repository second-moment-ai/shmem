package servermain

import (
	"os"
	"path/filepath"
	"testing"
)

func TestAuthMarker(t *testing.T) {
	root := t.TempDir()

	// A root never served with auth may run open.
	if err := checkAuthMarker(root, false); err != nil {
		t.Fatalf("fresh root, no auth: %v", err)
	}

	// Serving it with auth leaves the marker, owner-only.
	if err := checkAuthMarker(root, true); err != nil {
		t.Fatalf("with auth: %v", err)
	}
	fi, err := os.Stat(filepath.Join(root, authMarker))
	if err != nil {
		t.Fatalf("marker not written: %v", err)
	}
	if fi.Mode().Perm() != 0600 {
		t.Errorf("marker mode %v, want 0600", fi.Mode().Perm())
	}

	// Once marked, a start without auth (say, keys.json went missing)
	// refuses rather than running open.
	if err := checkAuthMarker(root, false); err == nil {
		t.Fatal("marked root, no auth: want an error")
	}

	// A root that doesn't exist yet still gets the marker on the first
	// authenticated start.
	fresh := filepath.Join(t.TempDir(), "not", "yet")
	if err := checkAuthMarker(fresh, true); err != nil {
		t.Fatalf("fresh root with auth: %v", err)
	}
	if _, err := os.Stat(filepath.Join(fresh, authMarker)); err != nil {
		t.Fatalf("marker not written in a new root: %v", err)
	}

	// Deleting the marker is the deliberate way back to running open.
	os.Remove(filepath.Join(root, authMarker))
	if err := checkAuthMarker(root, false); err != nil {
		t.Fatalf("marker removed: %v", err)
	}
}
