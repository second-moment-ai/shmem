//go:build !windows

package projects

import "github.com/second-moment-ai/shmem/internal/flock"

// lockLocalOnly takes the local-only list's cross-process lock.
func lockLocalOnly() (func(), error) { return flock.Lock(localOnlyPath() + ".lock") }
