package mcpserver

import (
	"fmt"
	"os"
	"testing"
)

// TestMain points HOME at a scratch directory, so no test reaches the
// developer's real ~/.shmem: an ask_memory answer on a stdio server, for
// one, records the once-per-machine usage-reporting offer there. Tests
// that need a home of their own still set HOME themselves.
func TestMain(m *testing.M) {
	home, err := os.MkdirTemp("", "mcpserver-home-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Setenv("HOME", home)
	os.Setenv("USERPROFILE", home)
	code := m.Run()
	os.RemoveAll(home)
	os.Exit(code)
}
