//go:build unix

package servermain

import (
	"fmt"
	"os"
	"syscall"
)

// sameOwner refuses to proceed unless this process runs as the owner of
// the server root, the user the server runs as.
func sameOwner(root string) error {
	fi, err := os.Stat(root)
	if err != nil {
		return fmt.Errorf("server root: %w", err)
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if uid := os.Getuid(); int(st.Uid) != uid {
		return fmt.Errorf("run this as the user that owns %s (uid %d), the server's user; this is uid %d", root, st.Uid, uid)
	}
	return nil
}
