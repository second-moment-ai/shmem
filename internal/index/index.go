// Package index provides fast lookup indexes for the shmem memory system.
package index

import "github.com/second-moment-ai/shmem/internal/types"

// FactSource is the minimal contract an index needs to hydrate itself lazily
// on first query. The db package's *store.FactStore satisfies this. Defined
// here to keep index/ free of an import cycle with db/.
type FactSource interface {
	All() ([]types.Fact, error)
}
