//go:build windows

package loginflow

import (
	"os/exec"
	"syscall"
)

// detach starts c without a console and in a process group of its own,
// so closing the agent's console doesn't end it.
func detach(c *exec.Cmd) {
	const detachedProcess = 0x00000008
	c.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP | detachedProcess}
}
