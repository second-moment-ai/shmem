//go:build !windows

package pending

import "github.com/second-moment-ai/shmem/internal/flock"

// tryLock takes a non-blocking exclusive flock on path; nil when held.
func tryLock(path string) func() { return flock.TryLock(path) }

// lock blocks until it holds an exclusive flock on path.
func lock(path string) (func(), error) { return flock.Lock(path) }
