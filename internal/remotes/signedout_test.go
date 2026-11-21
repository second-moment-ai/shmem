package remotes

import (
	"bytes"
	"testing"
)

func TestSignedOutLine(t *testing.T) {
	if got, want := SignedOutLine("https://shmem.example.com/mcp", true),
		"! signed out of shmem.example.com: answering from this machine only. shmem login to sync again"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got, want := SignedOutLine("https://shmem.example.com/mcp", false),
		"! signed out of shmem.example.com: saving on this machine only. shmem login to sync again"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestWarnSignedOutOncePerProcess(t *testing.T) {
	t.Setenv("SHMEM_QUIET", "")
	var b bytes.Buffer
	ResetSignedOutWarning(&b)
	t.Cleanup(func() { ResetSignedOutWarning(nil) })
	WarnSignedOut("https://shmem.example.com/mcp", true)
	WarnSignedOut("https://shmem.example.com/mcp", false)
	if got := bytes.Count(b.Bytes(), []byte("\n")); got != 1 {
		t.Errorf("printed %d lines:\n%s", got, b.String())
	}
}
