package cli

import (
	"os"
	"testing"
)

// TestMain keeps the prompt hook from spawning real processes: under
// `go test`, os.Executable is the test binary, and a detached
// `<test binary> pull --background` would re-run the whole suite.
// Tests that exercise the spawn install their own recorder.
func TestMain(m *testing.M) {
	spawnBackgroundPull = func() error { return nil }
	os.Exit(m.Run())
}
