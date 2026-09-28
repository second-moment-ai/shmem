//go:build !windows

package remotes

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// withLock acquires an exclusive flock on remotes.json.lock and runs
// fn. Lock released when fn returns.
func withLock(fn func() error) error {
	release, err := flock.Lock(Path() + ".lock")
	if err != nil {
		return fmt.Errorf("remotes lock: %w", err)
	}
	defer release()
	return fn()
}
