package staging

import (
	"github.com/second-moment-ai/shmem/internal/accountdb"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// The account's settings and cursors that older releases kept in files
// beside staging.db. Each is a row of the account database's state table
// under the name its file had (see accountdb.ReadState).
const (
	sharingState   = "sharing.json"
	rulesState     = "share-rules.yml"
	scanState      = "staging-state.json"
	deliveredState = "scan-delta.json"
	replayState    = "staging-replay.json"
)

// StateNames are the names of the account state this package keeps, for
// `shmem admin migrate` to bring in at once.
var StateNames = []string{sharingState, rulesState, scanState, deliveredState, replayState}

func readState(root, name string) ([]byte, bool, error) {
	return accountdb.ReadState(projects.LocationOf(root), accountdb.Account, name)
}

func writeState(root, name string, data []byte) error {
	return accountdb.WriteState(projects.LocationOf(root), accountdb.Account, name, data)
}

func deleteState(root, name string) error {
	return accountdb.DeleteState(projects.LocationOf(root), accountdb.Account, name)
}
