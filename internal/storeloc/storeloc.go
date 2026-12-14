// Package storeloc names where one account's stores live on disk.
//
// Callers pass a Location to the stores' OpenAt functions instead of
// building file paths themselves, so the layout is decided in one place.
package storeloc

import "path/filepath"

// Location is one account's data: its root directory and its fact
// database directory. The two differ when SHMEM_DB_PATH points the fact
// database outside the root.
type Location struct {
	// Root is the shmem root (SHMEM_ROOT, ~/.shmem, or an account's
	// directory on a server).
	Root string
	// DBPath is the fact database directory. Empty means Root/db.
	DBPath string
}

// FactDBPath returns the fact database directory.
func (l Location) FactDBPath() string {
	if l.DBPath != "" {
		return l.DBPath
	}
	return filepath.Join(l.Root, "db")
}

// LedgerPath returns the share ledger's database file.
func (l Location) LedgerPath() string { return filepath.Join(l.Root, "shares.db") }

// StagingPath returns the staging database file.
func (l Location) StagingPath() string { return filepath.Join(l.Root, "staging.db") }

// QueueDir returns the directory holding the push queue and its drain
// lock.
func (l Location) QueueDir() string { return filepath.Join(l.Root, "pending") }
