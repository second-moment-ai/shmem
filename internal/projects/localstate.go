package projects

import "github.com/second-moment-ai/shmem/internal/accountdb"

// An account's settings and state (share rules, the project registry,
// grants) are rows of the state table in its database, each under the
// name its file had in older releases (see accountdb.ReadState).

func init() { accountdb.LocationOf = LocationOf }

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
