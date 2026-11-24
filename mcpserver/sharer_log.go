package mcpserver

import (
	"log"
	"time"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The sharer's record of a cross-account share. A share or unshare into
// another account's project writes its event into THAT account's root,
// where the project lives and its readers' sweeps find it. The share log
// reads the reader's own root, so without a second copy the person who
// shared would see nothing of their own act until their machine's next
// sweep brought the project's copy down, and never on the server.
//
// So the server records the event in the caller's own root as well:
// the same fact id, so every copy dedups to one row wherever they meet,
// placed under the project's full ref ("alice/team"), the form a
// client's sweep gives replicas of that project, so the log names the
// right target and nothing reads it as one of the caller's own projects.
// It is the caller's own event, so it carries no replica marker. Only
// share and unshare events are recorded; a delete event is bookkeeping
// for the owner's machines, never a cross-account act.

// isSharerLogEvent reports whether fact metadata is a share or unshare
// event, the events a sharer's log shows.
func isSharerLogEvent(meta map[string]string) bool {
	if meta["kind"] != "share-event" {
		return false
	}
	ev := meta["event"]
	return ev == "share" || ev == "unshare"
}

// sharerScope is the caller's own root, for a scope that permission
// resolution pointed at another account's.
func sharerScope(scope RequestScope) RequestScope {
	own := RequestScope{User: scope.User, Owner: scope.User}
	if reg := userRegistry.Load(); reg != nil {
		own.Root = reg.LookupRoot(scope.User)
	}
	return own
}

// recordForSharer copies a share event just written into another
// account's root (scope, resolved cross-user) into the caller's own root.
// Best-effort: the share already happened, so a failure here is logged,
// never returned.
func recordForSharer(l llm.LLM, scope RequestScope, ev types.Fact) {
	if !scope.CrossUser || scope.User == "" || scope.Owner == "" || scope.Owner == scope.User || !isSharerLogEvent(ev.Metadata) {
		return
	}
	own := sharerScope(scope)
	ownPath, err := GetDBPathScoped(own)
	if err == nil {
		if targetPath, terr := GetDBPathScoped(scope); terr == nil && targetPath == ownPath {
			return // the same store: the event is already there
		}
	}
	meta := make(map[string]string, len(ev.Metadata))
	for k, v := range ev.Metadata {
		if k != store.ViaKey && k != store.ReplicaClaimKey {
			meta[k] = v
		}
	}
	ev.Metadata = meta
	ev.Project = ""
	ev.CallerUser, ev.OwnerUser = scope.User, scope.User
	ref := scope.Owner + "/" + scope.Project
	if err == nil {
		err = writeSharerCopy(l, own, ref, ev)
	}
	if err != nil {
		log.Printf("shmem: %s's %s into %s stands, but recording it in their own share log failed: %v",
			scope.User, ev.Metadata["event"], ref, err)
	}
}

// writeSharerCopy writes ev into own's root, placed in ref. Idempotent:
// a copy already there (same id) only gains the placement. A seam so
// tests can make it fail.
var writeSharerCopy = func(l llm.LLM, own RequestScope, ref string, ev types.Fact) error {
	return withWriteLockScoped(own, func() error {
		memDB, path, release, err := cachedDB(l, own)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)
		existing, err := memDB.Store.Get(ev.ID)
		if err != nil {
			return err
		}
		if existing == nil {
			if _, err := memDB.InsertFact(ev); err != nil {
				return err
			}
		}
		if _, err := memDB.Store.AddMembership(ev.ID, ref, own.User, time.Time{}); err != nil {
			return err
		}
		return memDB.Save()
	})
}
