//go:build !windows

package shareclient

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// withInboxLock runs fn holding an exclusive flock on the inbox's lock
// file.
func withInboxLock(fn func() error) error {
	release, err := flock.Lock(inboxPath() + ".lock")
	if err != nil {
		return fmt.Errorf("share inbox lock: %w", err)
	}
	defer release()
	return fn()
}
