// Command shmem provides CLI tools for the shmem memory system.
package main

import (
	"os"

	"github.com/second-moment-ai/shmem/cli"
	"github.com/second-moment-ai/shmem/internal/config"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	cli.ApplyHookRoot(os.Args[1:])
	config.LoadShmemEnv()
	cli.Execute(version, commit)
}
