//go:build !windows

package loginflow

import (
	"os/exec"
	"syscall"
)

// detach starts c in a session of its own, so the hangup that ends the
// agent's session doesn't end it.
func detach(c *exec.Cmd) {
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}
