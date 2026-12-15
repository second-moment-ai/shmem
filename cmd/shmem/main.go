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
	// With any argument (such as --help) it goes through the command tree.
	if len(os.Args) == 2 && os.Args[1] == "statusline" {
		statusline.Main()
		return
	}
	cli.ApplyHookRoot(os.Args[1:])
	config.LoadShmemEnv()
	cli.Execute(version, commit)
}
