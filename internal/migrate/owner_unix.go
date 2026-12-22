//go:build unix

package migrate

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

// sameOwner refuses to proceed unless this process runs as the owner of
// what the sweep writes into: the accounts directory, which the server
// made, or the root when there is none. The root alone does not say who
// the server runs as: a mounted volume's root can belong to uid 0 while
// the server, another user, owns everything in it.
func sameOwner(root string) error {
	dir := filepath.Join(root, "users")
	fi, err := os.Stat(dir)
	if err != nil {
		dir = root
		if fi, err = os.Stat(dir); err != nil {
			return fmt.Errorf("shmem root: %w", err)
		}
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if uid := os.Getuid(); int(st.Uid) != uid {
		return fmt.Errorf("run this as the user that owns %s (uid %d); this is uid %d", dir, st.Uid, uid)
	}
	return nil
}
