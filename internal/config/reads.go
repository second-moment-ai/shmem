package config

import (
	"os"
	"sort"
	"sync"
)

// Settings read once per process. Some settings are read from disk the
// first time they are needed and cached for the life of the process. That
// suits the CLI and the hooks, which exit after one command, but a stdio
// MCP server runs for a whole agent session and would keep serving a stale
// value. So each such reader records here the file it read, and the server
// re-execs itself when one has changed (mcpserver/stdio_replace.go). A new
// once-per-process setting must record its file the same way.

var (
	readsMu sync.Mutex
	reads   = map[string]os.FileInfo{} // nil: the file didn't exist
)

// RecordRead notes that the setting in path is about to be read and cached
// for the life of the process. Call it before reading, so a change made
// while reading is still seen as a change. Only the first call per path
// counts.
func RecordRead(path string) {
	info, err := os.Stat(path)
	if err != nil {
		info = nil
	}
	readsMu.Lock()
	defer readsMu.Unlock()
	if _, ok := reads[path]; !ok {
		reads[path] = info
	}
}

// ChangedReads returns the recorded files that were created, removed,
// replaced or rewritten since they were read, sorted.
func ChangedReads() []string {
	readsMu.Lock()
	defer readsMu.Unlock()
	var changed []string
	for path, then := range reads {
		now, err := os.Stat(path)
		if err != nil {
			now = nil
		}
		if !sameFile(then, now) {
			changed = append(changed, path)
		}
	}
	sort.Strings(changed)
	return changed
}

// sameFile reports whether two stats show the same, unmodified file.
// Editors often save by renaming a new file over the old one, which changes
// the file; an in-place write keeps it but changes its size or mtime.
func sameFile(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}
