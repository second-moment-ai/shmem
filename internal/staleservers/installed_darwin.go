package staleservers

import (
	"os"
	"syscall"
	"time"
)

// installedAt is when the file was put in place: the later of its
// modification and status-change times, since an archive extract keeps
// the release's mtime and a rename into place updates only the ctime.
func installedAt(info os.FileInfo) time.Time {
	t := info.ModTime()
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		if c := time.Unix(st.Ctimespec.Unix()); c.After(t) {
			t = c
		}
	}
	return t
}
