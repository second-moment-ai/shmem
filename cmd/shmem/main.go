// Command shmem provides CLI tools for the shmem memory system.
package main

import (
	"os"

	"github.com/second-moment-ai/shmem/cli"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/statusline"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	// The harness runs the status line after every message: skip the
	// command tree, agent auto-connect, telemetry and update checks.
	// A --root DIR (install writes one for a custom data root) is applied
	// first; any other argument (such as --help) goes through the command
	// tree.
	if len(os.Args) >= 2 && os.Args[1] == "statusline" && cli.StatuslineFastArgs(os.Args[2:]) {
		config.ApplyRootFlag(os.Args[2:])
		statusline.Main()
		return
	}
	cli.ApplyHookRoot(os.Args[1:])
	config.LoadShmemEnv()
	cli.Execute(version, commit)
}
