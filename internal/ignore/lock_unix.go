//go:build !windows

package ignore

import (
	"os"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/flock"
)

// lockRuleFiles takes a blocking exclusive flock on <root>/.shmemignore.lock,
// serializing rule-file writes. Best-effort: if the lock can't be taken
// the write goes ahead, still checked against its base version.
func lockRuleFiles(root string) func() {
	if err := os.MkdirAll(root, 0700); err != nil {
		return func() {}
	}
	release, err := flock.Lock(filepath.Join(root, ".shmemignore.lock"))
	if err != nil {
		return func() {}
	}
	return release
}
