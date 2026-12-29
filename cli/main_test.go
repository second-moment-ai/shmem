package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/testhome"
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
	// Keep the suite off the developer's real ~/.shmem, and off a
	// SHMEM_ROOT of their own, which would also change what install
	// writes (a --root on hooks). Tests that need a home or root set one.
	// The CLI-subprocess branch above inherits this environment.
	removeHome := testhome.Isolate()
	// The same for the session running the tests. An agent's config-dir
	// override (as Claude Code's CLAUDE_CONFIG_DIR) would point tests that
	// fake a home at the developer's real config, transcripts included,
	// and the agent's own variables would change the detected caller.
	// Tests of either set what they need.
	unsetAgentEnv()
	// Login, logout, install and the prompt hook write Claude Code's
	// settings (the connector deny rule); keep tests off the
	// developer's real ones. Tests of that wiring restore these.
	stubClaudeAppConnectors()
	// A finished index build removes the launchd or systemd job an
	// earlier version installed: keep tests off the real ones and the
	// real home directory.
	cleanup := stubIndexBuildJobs()
	code := m.Run()
	cleanup()
	removeHome()
	os.Exit(code)
}

// stubIndexBuildJobs points the scheduled index build's job files at a
// temporary directory and makes its launchctl and systemctl calls fail,
// so no test touches a real job. Tests of the job's removal install
// their own (fakeIndexBuildJobs). It returns a function removing the
// directory.
func stubIndexBuildJobs() func() {
	dir, err := os.MkdirTemp("", "shmem-index-build-jobs")
	if err != nil {
		dir = os.DevNull // no job files can be found there
	}
	indexjob.HomeDir = func() (string, error) { return dir, nil }
	indexjob.ConfigDir = func() (string, error) { return filepath.Join(dir, ".config"), nil }
	// The timer stamp's directory comes from $XDG_DATA_HOME when set.
	os.Unsetenv("XDG_DATA_HOME")
	indexjob.RunCommand = func(string, ...string) error { return errors.New("no launchctl or systemctl in tests") }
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

// agentHomeEnv are the agents' config-dir overrides that cli reads in
// place of a directory under $HOME.
var agentHomeEnv = []string{"CLAUDE_CONFIG_DIR", "CODEX_HOME", "GEMINI_CLI_HOME"}

// unsetAgentEnv clears the agent session's variables for the whole test
// binary: the config-dir overrides, the caller-agent label, and the
// variables agent detection reads.
func unsetAgentEnv() {
	for _, k := range append(append([]string{"SHMEM_CALLER_AGENT"}, agentHomeEnv...), caller.DetectionEnv()...) {
		os.Unsetenv(k)
	}
}
