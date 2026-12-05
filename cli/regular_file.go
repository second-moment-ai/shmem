package cli

import (
	"fmt"
	"io"
	"os"
)

// readRegularFile reads path when it is a regular file of at most max
// bytes. Files read from a repo the user is working in are the repo
// author's to choose: a symlink to /dev/zero (git stores symlinks) or a
// FIFO would otherwise make a hook read forever or block. Stat runs
// before Open, since opening a FIFO blocks.
func readRegularFile(path string, max int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", path)
	}
	if info.Size() > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, max)
	}
	return data, nil
}
