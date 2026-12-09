// Package indexjobtest fakes the scheduler an earlier version installed
// its nightly index-build job with, for tests of the job's removal.
package indexjobtest

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/indexjob"
)

// Fake points the job files at a fresh temporary home and records the
// launchctl or systemctl commands, which it does not run. It returns the
// home and the commands. It skips the test where earlier versions
// installed no job.
func Fake(t testing.TB) (home string, cmds *[]string) {
	t.Helper()
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("no index build job on this platform")
	}
	home = t.TempDir()
	// The timer stamp under the fake home.
	t.Setenv("XDG_DATA_HOME", "")
	ph, pc, pr := indexjob.HomeDir, indexjob.ConfigDir, indexjob.RunCommand
	t.Cleanup(func() { indexjob.HomeDir, indexjob.ConfigDir, indexjob.RunCommand = ph, pc, pr })
	indexjob.HomeDir = func() (string, error) { return home, nil }
	indexjob.ConfigDir = func() (string, error) { return filepath.Join(home, ".config"), nil }
	list := []string{}
	indexjob.RunCommand = func(name string, args ...string) error {
		list = append(list, name+" "+strings.Join(args, " "))
		return nil
	}
	return home, &list
}

// WriteLegacy writes the job files an earlier version installed to build
// dbPath's store at 3:00, as it wrote them (writeLegacy, per platform).
func WriteLegacy(t testing.TB, dbPath string) {
	t.Helper()
	files := indexjob.Files()
	if len(files) == 0 {
		t.Skip("no index build job on this platform")
	}
	if err := os.MkdirAll(filepath.Dir(files[0]), 0o755); err != nil {
		t.Fatal(err)
	}
	for i, content := range legacyFiles(indexjob.AbsDBPath(dbPath)) {
		if err := os.WriteFile(files[i], []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// Left is the job files still there.
func Left() []string {
	var left []string
	for _, f := range indexjob.Files() {
		if _, err := os.Stat(f); err == nil {
			left = append(left, f)
		}
	}
	return left
}
