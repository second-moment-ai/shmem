//go:build !windows

package accountdelete

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// fileMountedApart reports whether path is on a different device from
// its directory: a file bind-mounted over the directory's filesystem.
func fileMountedApart(path string) (bool, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	di, err := os.Stat(filepath.Dir(path))
	if err != nil {
		return false, err
	}
	f, ok1 := fi.Sys().(*syscall.Stat_t)
	d, ok2 := di.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && f.Dev != d.Dev, nil
}
