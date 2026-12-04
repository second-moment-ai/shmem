//go:build !windows

package projects

import (
	"os"
	"syscall"
)

// plantedByOther reports whether the marker described by info, in dir,
// may have been put there by another user: dir is writable by users
// other than its owner (as /tmp is) and the marker isn't this user's.
// The marker walk climbs to the filesystem root, so a marker planted in
// such a directory would otherwise file this user's sessions under a
// project of another user's choosing. A checkout owned by someone else
// but not writable by others (a devcontainer's bind mount, a teammate's
// shared checkout) is trusted as before.
func plantedByOther(dir string, info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == os.Getuid() {
		return false
	}
	di, err := os.Stat(dir)
	if err != nil {
		return true
	}
	return di.Mode().Perm()&0o022 != 0
}
