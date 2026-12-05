package loginflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// SyncCommand is the hidden `shmem` command that runs a login's first
// sync on its own, for a sign-in that didn't come from a terminal (the
// MCP login tool). FirstSyncFlag makes it a first sync; UploadFlag adds
// the upload of the projects the person chose to sync.
var SyncCommand = []string{"sync", "--background"}

// FirstSyncFlag makes SyncCommand a first sync with the account: its
// catch-up also fetches older history.
const FirstSyncFlag = "--first"

// UploadFlag makes SyncCommand upload this machine's memory first: the
// projects that aren't local-only (SyncChoice).
const UploadFlag = "--upload"

// shmemBinary finds the shmem CLI: beside this executable (shmem-mcp
// is installed next to it), else on PATH.
func shmemBinary() (string, error) {
	name := "shmem"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	if exe, err := os.Executable(); err == nil {
		if filepath.Base(exe) == name {
			return exe, nil
		}
		sib := filepath.Join(filepath.Dir(exe), name)
		if fi, err := os.Stat(sib); err == nil && !fi.IsDir() {
			return sib, nil
		}
	}
	return exec.LookPath(name)
}

// SpawnSync starts SyncCommand detached from this process and its
// session, so it finishes even when the agent session that signed in
// ends first: a first sync with first, uploading with upload. A
// variable so tests can observe it.
var SpawnSync = func(first, upload bool) error {
	args := append([]string{}, SyncCommand...)
	if first {
		args = append(args, FirstSyncFlag)
	}
	if upload {
		args = append(args, UploadFlag)
	}
	return SpawnShmem(args...)
}

// SpawnShmem starts the shmem CLI with args, detached from this process
// and its session and with no stdio, so it outlives the process that
// started it.
func SpawnShmem(args ...string) error {
	c, err := StartShmem(args...)
	if err != nil {
		return err
	}
	// Reap it when it exits, so a long-lived MCP server doesn't collect
	// finished children as zombies.
	go func() { _ = c.Wait() }()
	return nil
}

// StartShmem is SpawnShmem for a caller that waits on the child itself,
// to learn how it exited. The caller must Wait.
func StartShmem(args ...string) (*exec.Cmd, error) {
	bin, err := shmemBinary()
	if err != nil {
		return nil, err
	}
	c := exec.Command(bin, args...)
	c.Stdin, c.Stdout, c.Stderr = nil, nil, nil
	detach(c)
	if err := c.Start(); err != nil {
		return nil, err
	}
	return c, nil
}
