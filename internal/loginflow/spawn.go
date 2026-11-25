package loginflow

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// SyncCommand is the hidden `shmem` command that runs a login's first
// sync on its own, for a sign-in that didn't come from a terminal (the
// MCP login tool). FirstSyncFlag makes it a first sync; Upload.Args add
// the upload the person chose.
var SyncCommand = []string{"sync", "--background"}

// FirstSyncFlag makes SyncCommand a first sync with the account: its
// catch-up also fetches older history.
const FirstSyncFlag = "--first"

// UploadFlag makes SyncCommand upload all of this machine's memory
// first.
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
// ends first: a first sync with first, uploading what up says. A
// variable so tests can observe it.
var SpawnSync = func(first bool, up Upload) error {
	bin, err := shmemBinary()
	if err != nil {
		return err
	}
	args := append([]string{}, SyncCommand...)
	if first {
		args = append(args, FirstSyncFlag)
	}
	args = append(args, up.Args()...)
	c := exec.Command(bin, args...)
	c.Stdin, c.Stdout, c.Stderr = nil, nil, nil
	detach(c)
	if err := c.Start(); err != nil {
		return err
	}
	// Reap it when it exits, so a long-lived MCP server doesn't collect
	// finished syncs as zombies.
	go func() { _ = c.Wait() }()
	return nil
}
