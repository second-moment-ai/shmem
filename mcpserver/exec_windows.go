//go:build windows

package mcpserver

import "errors"

// Windows has no exec that keeps the process and its pipes, so a stdio
// server there never replaces itself. (A running .exe can't be renamed
// over either, so `shmem upgrade` can't replace one in use.)
const canExecSelf = false

func execSelf(path string, args, env []string) error {
	return errors.New("exec is not supported on Windows")
}
