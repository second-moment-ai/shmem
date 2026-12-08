//go:build unix

package cli

import (
	"fmt"
	"os"
	"os/user"
	"syscall"
)

// ownedByOther reports whether the file at path belongs to a user other
// than the one this process runs as, and that user's name (or uid).
func ownedByOther(path string) (string, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) == os.Geteuid() {
		return "", false
	}
	uid := fmt.Sprint(st.Uid)
	if u, err := user.LookupId(uid); err == nil {
		return u.Username, true
	}
	return "uid " + uid, true
}
