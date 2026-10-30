//go:build !windows

package index

import "github.com/second-moment-ai/shmem/internal/flock"

// lockBuild takes the cross-process embedding build lock.
func lockBuild(path string) (func(), error) { return flock.Lock(path) }
