//go:build !windows

package mcpserver

import "syscall"

const canExecSelf = true

// execSelf replaces the running process with path, keeping its pid and
// open stdin/stdout/stderr. It returns only on failure.
func execSelf(path string, args, env []string) error {
	return syscall.Exec(path, args, env)
}
