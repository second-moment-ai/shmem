package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// cliArgsEnv, when set in a test binary's environment, makes the binary
// run the shmem CLI with these JSON-encoded args instead of the tests,
// so a test can observe a command's real output and exit status (see
// runCLI).
const cliArgsEnv = "SHMEM_TEST_CLI_ARGS"

// TestMain keeps the prompt hook from spawning real processes: under
// `go test`, os.Executable is the test binary, and a detached
// `<test binary> pull --background` would re-run the whole suite.
// Tests that exercise the spawn install their own recorder.
func TestMain(m *testing.M) {
	if raw := os.Getenv(cliArgsEnv); raw != "" {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			os.Exit(2)
		}
		os.Args = append([]string{"shmem"}, args...)
		stubClaudeAppConnectors()
		cleanup := stubIndexBuildJobs()
		Execute("test", "none")
		cleanup()
		os.Exit(0)
	}
	spawnBackgroundPull = func() error { return nil }
	spawnHistoryDownload = func(string) error { return nil }
	// A developer's own SHMEM_ROOT would change what install writes (a
	// --root on hooks) and where tests read; tests that need a root set one.
	os.Unsetenv("SHMEM_ROOT")
	// Login, logout, install and the prompt hook write Claude Code's
	// settings (the connector deny rule); keep tests off the
	// developer's real ones. Tests of that wiring restore these.
	stubClaudeAppConnectors()
	// A deferred index build schedules a launchd or systemd job: keep
	// tests off the real ones and the real home directory.
	cleanup := stubIndexBuildJobs()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// stubIndexBuildJobs points the scheduled index build's job files at a
// temporary directory and makes its launchctl and systemctl calls fail,
// so a deferred build falls back to the reminder as it does where there
// is no scheduler, and leaves no job behind. Tests of the scheduler
// install their own (fakeIndexBuildJobs). It returns a function removing
// the directory.
func stubIndexBuildJobs() func() {
	dir, err := os.MkdirTemp("", "shmem-index-build-jobs")
	if err != nil {
		dir = os.DevNull // job files then fail to write: no job, as wanted
	}
	indexBuildHomeDir = func() (string, error) { return dir, nil }
	indexBuildConfigDir = func() (string, error) { return filepath.Join(dir, ".config"), nil }
	// The timer stamp's directory comes from $XDG_DATA_HOME when set.
	os.Unsetenv("XDG_DATA_HOME")
	indexBuildRunCommand = func(string, ...string) error { return errors.New("no launchctl or systemctl in tests") }
	return func() {
		if dir != os.DevNull {
			os.RemoveAll(dir)
		}
	}
}

// stubClaudeAppConnectors makes the connector wiring a no-op.
func stubClaudeAppConnectors() {
	connectorsOnLogin = func() error { return nil }
	connectorsOnLogout = func() error { return nil }
	connectorsSync = func() error { return nil }
	connectorsDaily = func() {}
}
