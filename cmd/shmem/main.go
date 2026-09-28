// Command shmem provides CLI tools for the shmem memory system.
package main

import (
	"github.com/second-moment-ai/shmem/cli"
	"github.com/second-moment-ai/shmem/internal/config"
)

// Set by goreleaser ldflags.
var (
	version = "dev"
	commit  = "none"
)

func main() {
	config.LoadShmemEnv()
	cli.Execute(version, commit)
}
