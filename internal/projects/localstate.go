package projects

import "github.com/second-moment-ai/shmem/internal/accountdb"

// This machine's own state (sync cursors, caches of what the server
// said, which agents have connected) is rows of the state table in
// <root>/local.db, each under the name its file had in older releases
// (see accountdb.ReadState).

func init() { accountdb.LocationOf = LocationOf }

// ReadLocalState returns the machine state called name under the active
// root, and whether there is any. An unreadable database reads as none.
func ReadLocalState(name string) ([]byte, bool) {
	return ReadLocalStateAt(GetShmemRoot(), name)
}

// ReadLocalStateAt is ReadLocalState for the given root.
func ReadLocalStateAt(root, name string) ([]byte, bool) {
	data, ok, err := accountdb.ReadState(LocationOf(root), accountdb.Local, name)
	return data, ok && err == nil
}

// WriteLocalState replaces the machine state called name under the
// active root.
func WriteLocalState(name string, data []byte) error {
	return WriteLocalStateAt(GetShmemRoot(), name, data)
}

// WriteLocalStateAt is WriteLocalState for the given root.
func WriteLocalStateAt(root, name string, data []byte) error {
	return accountdb.WriteState(LocationOf(root), accountdb.Local, name, data)
}

// DeleteLocalState removes the machine state called name under the
// active root.
func DeleteLocalState(name string) error {
	return accountdb.DeleteState(LocationOf(GetShmemRoot()), accountdb.Local, name)
}

// ReadAccountStateAt returns the account state called name for the
// account rooted at root (a row of its database's state table), and
// whether there is any.
func ReadAccountStateAt(root, name string) ([]byte, bool, error) {
	return accountdb.ReadState(LocationOf(root), accountdb.Account, name)
}

// WriteAccountStateAt replaces the account state called name for the
// account rooted at root.
func WriteAccountStateAt(root, name string, data []byte) error {
	return accountdb.WriteState(LocationOf(root), accountdb.Account, name, data)
}
