//go:build !windows

package collab

import "github.com/second-moment-ai/shmem/internal/flock"

func lockState(path string) (func(), error) { return flock.Lock(path) }
