//go:build !windows

package scope

import "github.com/second-moment-ai/shmem/internal/flock"

// lock takes the list's cross-process lock.
func lock() (func(), error) { return flock.Lock(listPath() + ".lock") }
