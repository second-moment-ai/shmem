package mcpserver

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Server-side retraction on delete. A subscriber's copy of a shared
// fact leaves only when an unshare share-event reaches its sweep
// (sync.ApplyShareEvents); a fact that simply vanishes from the owner's
// root is never noticed. The grants that make a project shared live
// here, on the server, so the server — not whichever client issued the
// delete — writes that event into every shared project holding the fact
// before the bytes go.

// retractionBatch bounds how many ids one unshare event names, so a
// bulk delete (a whole project) never mints an event near the fact
// size cap. Subscribers apply each event independently.
const retractionBatch = 500

// sharedProjectDir resolves a project's config dir in the scope's root
// ("" when the name is not a plain project name).
func sharedProjectDir(scope RequestScope, project string) string {
	if project == "" || project == "default" || projects.ValidateProjectName(project) != nil {
		return ""
	}
	if scope.Root == "" {
		p, err := projects.GetProjectPath(project)
		if err != nil {
			return ""
		}
		return p
	}
	return filepath.Join(scope.Root, "projects", project)
}

// isSharedProject reports whether a project in the scope's root has an
// audience: at least one group grant in its .permissions.json. A
// project without grants is organization only — retracting from it
// would reach nobody, so it gets no event.
func isSharedProject(scope RequestScope, project string) bool {
	dir := sharedProjectDir(scope, project)
	if dir == "" {
		return false
	}
	pp, err := permissions.LoadProjectPermissions(dir)
	return err == nil && pp != nil && len(pp.Grants) > 0
}

// retractionActor names who a server-written event is attributed to:
// the authenticated account, or the local caller identity on an
// unauthenticated (STDIO / local) server.
func retractionActor(scope RequestScope) string {
	if scope.User != "" {
		return scope.User
	}
	return os.Getenv("SHMEM_CALLER_USER")
}

// deleteFact is the server's per-fact delete, a seam so tests can make
// a delete fail part-way.
var deleteFact = func(memDB *db.MemoryDB, id types.FactID) (bool, error) { return memDB.Delete(id) }

// retractionPlan maps each shared project to the ids a delete will
// retract from it.
type retractionPlan map[string][]types.FactID

// planRetractions finds, for facts about to be deleted, every shared
// project (per isSharedProject) holding one of them that allow admits.
// It reads memberships only; nothing is written. Must run under the
// root's write lock, before the delete — the memberships it reads are
// gone afterwards.
//
// allow is the access boundary: a deleter retracts only from projects
// they can write. Idempotent against a client that already retracted:
// an unshare moves the membership out of the project first, so a fact
// no longer in a project is not planned there.
func planRetractions(memDB *db.MemoryDB, scope RequestScope, ids []types.FactID, allow func(project string) bool) (retractionPlan, error) {
	plan := retractionPlan{}
	shared := map[string]bool{}
	seen := map[types.FactID]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		ms, err := memDB.Store.MembershipsOf(id)
		if err != nil {
			return nil, err
		}
		for _, m := range ms {
			ok, known := shared[m.Project]
			if !known {
				ok = allow(m.Project) && isSharedProject(scope, m.Project)
				shared[m.Project] = ok
			}
			if ok {
				plan[m.Project] = append(plan[m.Project], id)
			}
		}
	}
	return plan, nil
}

// publishRetractions writes the planned unshare events, restricted to
// the ids the delete actually removed (done): a fact a failed delete
// left in place must not be retracted from its readers. One event per
// retractionBatch ids per project. Runs after the delete; if it never
// runs (a crash in between), subscribers still drop the copies, since
// their sweep sees they hold more of the space than the server reports
// and reconciles.
//
// Returns the ids retracted per project, and the events written.
func publishRetractions(memDB *db.MemoryDB, scope RequestScope, plan retractionPlan, done map[types.FactID]bool) (map[string][]string, []types.Fact, error) {
	names := make([]string, 0, len(plan))
	for p := range plan {
		names = append(names, p)
	}
	sort.Strings(names)

	retracted := map[string][]string{}
	var events []types.Fact
	actor := retractionActor(scope)
	for _, project := range names {
		var pids []string
		for _, id := range plan[project] {
			if done[id] {
				pids = append(pids, string(id))
			}
		}
		for start := 0; start < len(pids); start += retractionBatch {
			ev := sharing.EventFact("unshare", actor, pids[start:min(start+retractionBatch, len(pids))])
			ev.Project = project
			ev.OwnerUser = actor
			if scope.CrossUser {
				// Written into someone else's root: the same replica
				// marker a grantee's own add_membership event gets.
				ev.Metadata[store.ViaKey] = store.ViaWire
			}
			if _, err := memDB.InsertFact(ev); err != nil {
				return retracted, events, fmt.Errorf("retract from %s: %w", project, err)
			}
			events = append(events, ev)
		}
		if len(pids) > 0 {
			retracted[project] = pids
		}
	}
	return retracted, events, nil
}

// publishOwnDeletes writes the delete events that carry a delete to the
// root owner's other machines (sync.ApplyDeleteEvents): their own-root
// pull only adds, so without an event a pulled copy of a deleted fact
// stays there for good. Only ids the delete actually removed (done) are
// named, so the events never advertise an id the root did not hold.
// A cross-user delete writes none: it is an unshare from one project,
// already carried by its unshare event, never a delete from the
// owner's root.
func publishOwnDeletes(memDB *db.MemoryDB, scope RequestScope, ids []types.FactID, done map[types.FactID]bool) error {
	if scope.CrossUser {
		return nil
	}
	var gone []string
	seen := map[types.FactID]bool{}
	for _, id := range ids {
		if done[id] && !seen[id] {
			seen[id] = true
			gone = append(gone, string(id))
		}
	}
	for _, ev := range sharing.DeleteEventFacts(retractionActor(scope), gone) {
		if _, err := memDB.InsertFact(ev); err != nil {
			return fmt.Errorf("record the delete for your other machines: %w", err)
		}
	}
	return nil
}

// retractionNotes renders one line per project facts were retracted
// from, matching the client's delete notes.
func retractionNotes(retracted map[string][]string) string {
	names := make([]string, 0, len(retracted))
	for p := range retracted {
		names = append(names, p)
	}
	sort.Strings(names)
	out := ""
	for _, p := range names {
		out += fmt.Sprintf("\nRetracted %d fact(s) from %s; its readers drop them on their next sync.", len(retracted[p]), p)
	}
	return out
}
