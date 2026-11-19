package cli

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func writeTestRemote(t *testing.T, root string) {
	t.Helper()
	data := `{"version":1,"default":"origin","remotes":{"origin":{"url":"https://memory.example.com/mcp","token":"tok"}}}`
	if err := os.WriteFile(filepath.Join(root, "remotes.json"), []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestCatchUpResultLines(t *testing.T) {
	self := shortHostname()
	cases := []struct {
		name     string
		n        int
		machines []string
		older    bool
		want     []string
	}{
		{"one machine, older downloading", 2140, []string{"dan-mbp", self}, true, []string{
			"✓ caught up on the last 30 days: 2,140 memories from dan-mbp",
			"· older memories are downloading in the background. shmem status shows when it's done",
		}},
		{"two machines", 12, []string{"dan-mbp", "work", "dan-mbp"}, false, []string{
			"✓ caught up on the last 30 days: 12 memories from dan-mbp and work",
		}},
		{"many machines", 5, []string{"a", "b", "c", "d"}, false, []string{
			"✓ caught up on the last 30 days: 5 memories from a, b and 2 more",
		}},
		{"only this machine", 1, []string{self}, false, []string{
			"✓ caught up on the last 30 days: 1 memory",
		}},
		{"nothing yet", 0, nil, true, []string{
			"✓ caught up on the last 30 days: no memories there yet",
			"· older memories are downloading in the background. shmem status shows when it's done",
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := catchUpResultLines(c.n, c.machines, c.older); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %q\nwant %q", got, c.want)
			}
		})
	}
}

// Login's entry point records the download and spawns it once; a
// machine with nothing configured spawns nothing.
func TestStartHistoryDownload_SpawnsDetachedDownload(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	var spawned []string
	orig := spawnHistoryDownload
	spawnHistoryDownload = func(name string) error { spawned = append(spawned, name); return nil }
	t.Cleanup(func() { spawnHistoryDownload = orig })

	if startHistoryDownload("") {
		t.Error("no remote configured, yet older memories are downloading")
	}
	if len(spawned) != 0 {
		t.Fatalf("spawned %v with no remote", spawned)
	}

	writeTestRemote(t, root)
	if !startHistoryDownload("") {
		t.Error("startHistoryDownload = false on a fresh sign-in")
	}
	if len(spawned) != 1 {
		t.Fatalf("spawned %d downloads, want 1", len(spawned))
	}
	// The pull path resumes it while unfinished (the spawn above was a
	// recorder, so nothing holds the lock).
	resumeHistoryDownload("", false)
	if len(spawned) != 2 {
		t.Errorf("resume spawned %d total, want 2", len(spawned))
	}
}
