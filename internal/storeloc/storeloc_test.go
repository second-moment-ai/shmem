package storeloc

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// The root's own db directory under another spelling is not "elsewhere".
func TestFactsElsewhereSeesThroughASymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need privileges on Windows")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "db"), 0700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(filepath.Join(root, "db"), link); err != nil {
		t.Fatal(err)
	}
	if (Location{Root: root, DBPath: link}).FactsElsewhere() {
		t.Error("a symlink to the root's db directory counts as elsewhere")
	}
	if !(Location{Root: root, DBPath: t.TempDir()}).FactsElsewhere() {
		t.Error("another directory does not count as elsewhere")
	}
	if (Location{Root: root, DBPath: filepath.Join(root, "db")}).FactsElsewhere() {
		t.Error("the root's own db directory counts as elsewhere")
	}
}
