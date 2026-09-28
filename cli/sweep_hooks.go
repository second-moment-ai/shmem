package cli

import (
	"os"
	"os/exec"

	"github.com/second-moment-ai/shmem/internal/sync"
)

// maybeSpawnSweep is called from the UserPromptSubmit hook so an agent
// that reads memory only through hooks and the local MCP server still
// picks up teammates' shares and their deletions. It must add no
// latency to the prompt: sync.ClaimBackgroundSweep reads local files
// only (never dials), and the pull itself runs in a detached
// `shmem pull --background` that outlives the hook. At most one spawn
// per sweep interval, and none while another sync is running. A spawn
// that fails is not recorded, so the next prompt tries again.
func maybeSpawnSweep() {
	claim := sync.ClaimBackgroundSweep("")
	if claim == nil {
		return
	}
	if err := spawnBackgroundPull(); err != nil {
		claim.Release()
		return
	}
	claim.Commit()
}

// spawnBackgroundPull starts the detached pull. A variable so tests
// can observe spawns without starting processes.
var spawnBackgroundPull = func() error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	c := exec.Command(exe, "pull", "--background")
	c.Stdout, c.Stderr, c.Stdin = nil, nil, nil
	if err := c.Start(); err != nil {
		return err
	}
	return c.Process.Release()
}
