//go:build !windows

package cli

import "github.com/second-moment-ai/shmem/internal/flock"

// tryLockAgents takes a non-blocking exclusive flock on path; nil when held.
func tryLockAgents(path string) func() { return flock.TryLock(path) }
