package cli

import (
	"time"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/types"
)

// gatherFactsSince loads recent capture-plane facts for distillation
// windows. Thin wrapper over the scan pipeline's gatherer so the two
// paths can never diverge on what counts as session activity
// (share-events, replicas, and prior distillation outputs are all
// excluded there).
func gatherFactsSince(since time.Time, limit int, project string) ([]types.Fact, error) {
	return staging.GatherFacts(projects.GetActiveDBPath(), since, limit, project, getCallerUser())
}
