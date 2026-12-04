//go:build !windows

package projects

import (
	"os"
	"syscall"
)

// ownedByMe reports whether info's file belongs to this process's user.
// The marker walk climbs to the filesystem root, through directories
// other users can write (/tmp); a marker one of them planted there would
// otherwise file this user's sessions under a project of their choosing.
func ownedByMe(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return true
	}
	return int(st.Uid) == os.Getuid()
}
