package pending

import "os"

// mkdirIfNeeded is the small filesystem helper Open uses to ensure the
// queue's parent directory exists. shmem-on-disk surfaces use 0700 for
// every directory (user-private), so we match that.
func mkdirIfNeeded(dir string) error {
	if dir == "" {
		return nil
	}
	if _, err := os.Stat(dir); err == nil {
		return nil
	}
	return os.MkdirAll(dir, 0700)
}
