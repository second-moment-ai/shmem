// Package storeloc names where one account's stores live on disk.
//
// Callers pass a Location to the stores' OpenAt functions instead of
// building file paths themselves, so the layout is decided in one place.
package storeloc

import (
	"os"
	"path/filepath"
)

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

// StoreFile returns the account's database file: the fact store of the
// root, which also holds the tables of the share ledger and staging.
//
// It belongs to the root. When SHMEM_DB_PATH points the facts somewhere
// else, the account's own tables stay here, so they are not written into
// whatever database that variable names (a read-only corpus, a shared
// dataset) and are still there once it is unset.
func (l Location) StoreFile() string {
	if l.Root == "" {
		return filepath.Join(l.FactDBPath(), "facts", "shmem.db")
	}
	return filepath.Join(l.Root, "db", "facts", "shmem.db")
}

// FactStoreFile returns the database file that holds the facts: the
// account's own database unless SHMEM_DB_PATH names another.
func (l Location) FactStoreFile() string {
	return filepath.Join(l.FactDBPath(), "facts", "shmem.db")
}

// FactsElsewhere reports whether the facts are in a database other than
// the account's own (see StoreFile).
func (l Location) FactsElsewhere() bool {
	if l.Root == "" {
		return false
	}
	facts, own := filepath.Clean(l.FactDBPath()), filepath.Join(filepath.Clean(l.Root), "db")
	if facts == own {
		return false
	}
	// The same directory under another spelling (a symlink, a relative
	// path) is still the account's own.
	a, errA := os.Stat(facts)
	b, errB := os.Stat(own)
	return errA != nil || errB != nil || !os.SameFile(a, b)
}

// LedgerPath returns the database file the share ledger had to itself
// in older releases.
func (l Location) LedgerPath() string { return filepath.Join(l.Root, "shares.db") }

// StagingPath returns the database file staging had to itself in older
// releases.
func (l Location) StagingPath() string { return filepath.Join(l.Root, "staging.db") }

// QueueDir returns the directory holding the push queue and its drain
// lock.
func (l Location) QueueDir() string { return filepath.Join(l.Root, "pending") }
