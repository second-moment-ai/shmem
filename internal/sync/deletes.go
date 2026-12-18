package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Own-root delete propagation. Deleting a fact removes it from the
// user's server root, but the user's other machines hold pulled copies,
// and the own-root pull only ever adds: a fact that simply vanishes
// from the root is never noticed. So the server, when it deletes facts
// from a root, also writes an id-only delete event into that root's
// fact stream (kind=share-event, event=delete, fact_ids a comma-joined
// id list, no content). Every machine of the account pulls the event
// with the rest of the stream and applies it here.
//
// Which local copies an event deletes: every local fact whose id it
// names, pulled or authored on this machine alike. A fact keeps one id
// on every database it reaches, so the id IS the fact; the server lists
// an id only after deleting that fact from the root, which means the
// fact had already synced; and a fact deleted anywhere by its owner is
// meant to be gone everywhere for that owner. A copy authored here is
// no exception: it reached the server (that is how the server could
// delete it), and keeping it would only strand it on this machine. Its
// queued push, if any, is withdrawn first so a later drain cannot put
// the fact back on the server.
//
// The one exception is a copy also placed in a foreign space (a local
// membership under an "owner/name" ref): those bytes belong to that
// space, whose sweep and its unshare events decide when they go.

// DeleteEvent is the share-event name of an own-root delete event.
const DeleteEvent = "delete"

// IsDeleteEvent reports whether f is an own-root delete event.
func IsDeleteEvent(f types.Fact) bool {
	return f.Metadata["kind"] == "share-event" && f.Metadata["event"] == DeleteEvent
}

// UnsyncEvent is the share-event name of an own-root unsync event: a
// project was taken off the account (unsync_project), and the facts it
// names, which stay on the account in other projects, left that
// project there. It carries the project in UnsyncedProjectKey. The
// facts that were only in the project got delete events instead.
const UnsyncEvent = "unsync"

// UnsyncedProjectKey is the metadata key naming an unsync event's
// project. The project rides metadata, not the event's own membership,
// so the event doesn't keep the project alive on the account.
const UnsyncedProjectKey = "unsynced_project"

// IsUnsyncEvent reports whether f is an own-root unsync event.
func IsUnsyncEvent(f types.Fact) bool {
	return f.Metadata["kind"] == "share-event" && f.Metadata["event"] == UnsyncEvent
}

// IsOwnRootEvent reports whether f is bookkeeping for the account's own
// machines (a delete or unsync event): applied on pull, never stored as
// memory, never uploaded, and not sharing history.
func IsOwnRootEvent(f types.Fact) bool { return IsDeleteEvent(f) || IsUnsyncEvent(f) }

// trustedDeleteEvent reports whether a pulled delete event may delete
// local facts. Only the root's owner deletes from it, so the event
// must be native to the root — no replica marker, which the server
// stamps on bytes another account wrote into it — and, when this
// machine knows its account, attributed to that account (the server
// stamps caller_user from the token, so another writer cannot assume
// it). An unknown account means the remote does not authenticate
// accounts, and then everyone writing to the root is its owner.
func trustedDeleteEvent(f types.Fact, account string) bool {
	if !IsOwnRootEvent(f) || f.Metadata[store.ViaKey] != "" {
		return false
	}
	return account == "" || f.CallerUser == account
}

// deleteEventIDs returns the ids a delete event names.
func deleteEventIDs(f types.Fact) []types.FactID {
	var ids []types.FactID
	for _, id := range strings.Split(f.Metadata["fact_ids"], ",") {
		if id = strings.TrimSpace(id); types.ValidFactID(id) {
			ids = append(ids, types.FactID(id))
		}
	}
	return ids
}

// ApplyDeleteEvents applies the own-root delete events among just-pulled
// facts (see the rule above): each named fact's queued push is
// withdrawn from q (nil skips that), then its local copy is deleted.
// account is the account this machine authenticates as ("" only when
// the remote names no account; a failed lookup must not call this);
// events not attributed to it are ignored. Pulled facts that are not
// delete events are untouched. Idempotent: a replayed event finds
// nothing left to delete. Returns how many local facts were deleted,
// and an error when an event could not be fully applied, so the caller
// can pull it again rather than move past it.
//
// Unsync events among them are applied too (applyUnsyncEvents). Neither
// kind touches this machine's copy of a fact in a project local-only
// here (projects.LocalOnlySet): taking a project off the account is
// what made it local-only, and its facts stay on this machine.
// A project that is merely off a scoped machine's list (internal/scope)
// is not treated so: its copies here came from the account, and a
// delete made on another machine still reaches them.
func ApplyDeleteEvents(memDB *db.MemoryDB, q *pending.Queue, account string, pulled []types.Fact) (int, error) {
	localOnly := projects.LoadLocalOnly()
	firstErr := applyUnsyncEvents(memDB, account, localOnly, pulled)
	// A fact that arrives after the event deleting it, in the same page,
	// was put back on the account since (project sync re-uploads with
	// the same ids): the delete is history, and the fact stands.
	lastSeen := map[types.FactID]int{}
	for i, f := range pulled {
		if !IsOwnRootEvent(f) {
			lastSeen[f.ID] = i
		}
	}
	var ids []types.FactID
	seen := map[types.FactID]bool{}
	for i, f := range pulled {
		if !IsDeleteEvent(f) || !trustedDeleteEvent(f, account) {
			continue
		}
		for _, id := range deleteEventIDs(f) {
			if j, ok := lastSeen[id]; ok && j > i {
				continue
			}
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	if len(ids) == 0 {
		return 0, firstErr
	}

	if q != nil {
		var keys []string
		for _, id := range ids {
			if f, _ := memDB.Store.Get(id); f != nil && f.DedupKey != "" {
				keys = append(keys, f.DedupKey)
			}
		}
		if _, err := q.Remove(ids, keys); err != nil {
			// Deleting while the push stays queued would only have the
			// next drain restore the fact on the server.
			return 0, fmt.Errorf("withdraw the queued push of a fact deleted on another machine: %w", err)
		}
	}

	deleted := 0
	for _, id := range ids {
		if inForeignSpace(memDB, id) || inLocalOnly(memDB, id, localOnly) {
			continue
		}
		ok, err := memDB.Delete(id)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("delete a fact deleted on another machine: %w", err)
			}
			continue
		}
		if ok {
			deleted++
		}
	}
	if deleted > 0 {
		memDB.Save()
	}
	return deleted, firstErr
}

// applyUnsyncEvents applies the trusted unsync events among pulled: the
// facts each names leave its project in the local store. They stay
// here: on the account they are still in other projects. An event for a
// project local-only here is this machine's own unsync coming back, and
// changes nothing.
//
// It returns the first error, so the caller pulls the page again rather
// than move past an event it didn't apply.
func applyUnsyncEvents(memDB *db.MemoryDB, account string, localOnly projects.LocalOnlySet, pulled []types.Fact) error {
	removed := 0
	var firstErr error
	for _, f := range pulled {
		if !IsUnsyncEvent(f) || !trustedDeleteEvent(f, account) {
			continue
		}
		project := f.Metadata[UnsyncedProjectKey]
		if projects.IsDefault(project) || localOnly.Has(project) {
			continue
		}
		for _, id := range deleteEventIDs(f) {
			ok, err := memDB.Store.RemoveMembership(id, project)
			if err != nil && firstErr == nil {
				firstErr = fmt.Errorf("take a fact out of a project unsynced on another machine: %w", err)
			}
			if ok {
				removed++
			}
		}
	}
	if removed > 0 {
		if err := memDB.Save(); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("save after an unsync on another machine: %w", err)
		}
	}
	return firstErr
}

// inLocalOnly reports whether the local store places the fact only in
// projects local-only here (a fact in no project is in the default
// one). A fact also in a project that syncs is still the account's
// there, so a delete from the account applies to it.
func inLocalOnly(memDB *db.MemoryDB, id types.FactID, localOnly projects.LocalOnlySet) bool {
	if len(localOnly) == 0 {
		return false
	}
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		return true // unknown: leave the bytes alone
	}
	if len(ms) == 0 {
		return localOnly.Has("")
	}
	for _, m := range ms {
		if !localOnly.Has(m.Project) {
			return false
		}
	}
	return true
}

// inForeignSpace reports whether the local store places the fact in
// another account's space ("owner/name").
func inForeignSpace(memDB *db.MemoryDB, id types.FactID) bool {
	ms, err := memDB.Store.MembershipsOf(id)
	if err != nil {
		return true // unknown: leave the bytes alone
	}
	for _, m := range ms {
		if strings.Contains(m.Project, "/") {
			return true
		}
	}
	return false
}

// ApplyDeleteEvents is the package function on this machine's store
// and pending queue. account overrides the cached account identity
// when non-empty.
func (s *SyncedMemoryDB) ApplyDeleteEvents(account string, pulled []types.Fact) (int, error) {
	if account == "" {
		account = s.account
	}
	return ApplyDeleteEvents(s.local, s.queue, account, pulled)
}

// errAccountUnknown means delete events were not applied because the
// account they must be attributed to could not be looked up.
var errAccountUnknown = errors.New("the account to check delete events against could not be looked up")

// DeleteEventAccount resolves the account delete events are checked
// against, from an account lookup's answer: the account when the lookup
// named one, "" when the remote names no account (it does not
// authenticate, or predates whoami), and ok=false when the lookup
// failed. A failed lookup says nothing about who may write to the root,
// so events must not be applied on it; cached is used instead when
// this machine learned its account before.
func DeleteEventAccount(account string, err error, cached string) (string, bool) {
	switch {
	case err == nil && account != "":
		return account, true
	case cached != "":
		return cached, true
	case err == nil || remotedb.NamesNoAccount(err):
		return "", true
	default:
		return "", false
	}
}

// applyPulledDeletes is ApplyDeleteEvents for the own-root pull. The
// first page carrying a delete event learns the account when this
// machine never has, so the attribution check has something to check.
// An error means the page's events were not all applied, and the
// caller must not move its cursor past them.
func (s *SyncedMemoryDB) applyPulledDeletes(ctx context.Context, pulled []types.Fact) (int, error) {
	hasEvent := false
	for _, f := range pulled {
		if IsOwnRootEvent(f) {
			hasEvent = true
			break
		}
	}
	if !hasEvent {
		return 0, nil
	}
	if s.account == "" {
		actx, cancel := context.WithTimeout(ctx, 5*time.Second)
		account, err := s.RefreshAccount(actx)
		cancel()
		if _, ok := DeleteEventAccount(account, err, s.account); !ok {
			return 0, fmt.Errorf("%w: %v", errAccountUnknown, err)
		}
	}
	return s.ApplyDeleteEvents("", pulled)
}
