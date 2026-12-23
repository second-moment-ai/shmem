//go:build !windows

package staleservers

import "syscall"

const canSignal = true

// terminate asks a server to exit; it ends like a closed session.
func terminate(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }
