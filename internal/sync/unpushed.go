package sync

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// OwnFact reports whether f was written in this root by its own user:
// no via marker (a replica pulled or shared in already lives on a
// server under its owner) and owned by account or the author stamp
// (or by no one). A fact owned by anyone else is a teammate's replica
// from before the via marker. With neither identity known, only an
// owner-less fact counts. Only own facts may be uploaded as the
// pusher's: uploading any other would file it under their account.
func OwnFact(f types.Fact, account, stamp string) bool {
	if f.Metadata[store.ViaKey] != "" {
		return false
	}
	if f.OwnerUser == "" {
		return true
	}
	return f.OwnerUser == account || f.OwnerUser == stamp
}

// UploadableFact reports whether f is one of this root's own memories
// to upload: an own fact (OwnFact) that is not a share event. It is
// what the push queue sends and what login counts; share events are
// bookkeeping, not memories.
func UploadableFact(f types.Fact, account, stamp string) bool {
	return f.Metadata["kind"] != "share-event" && OwnFact(f, account, stamp)
}

// FullUploadFact reports whether a full upload (push --all, a first
// sign-in's upload) sends f: an own fact, share and unshare events
// included, but not an own-root delete event. A share made before this
// machine ever signed in exists only here, and a full upload is the
// one path that takes it to the account, so other machines and the
// share log see it. Delete events are written on the server by
// delete_memory itself.
func FullUploadFact(f types.Fact, account, stamp string) bool {
	return !IsOwnRootEvent(f) && OwnFact(f, account, stamp)
}

// Unpushed returns this root's own facts (OwnFact) that carry no
// dedup key — written before a remote was configured, imported, or by
// a path that bypassed the sync layer — the candidates QueueFacts
// delivers. A fact written through InsertFact carries a dedup key and
// is not a candidate, nor is one waiting in the push queue, nor one a
// push delivered (FlushPending stores
// the key once the server confirms it), nor one whose computed key
// another local row already holds, nor a share-event fact: the
// share flow places those on the server itself and inserts only the
// local copy.
//
// No dedup key does not prove a fact never reached the server: a full
// push (push --all, migrate-to-hosted) uploaded such facts under the
// server's own ids, and an older queue sent them without storing the
// key locally. Every one of those paths sent ComputeDedupKey over the
// same stored content, author, and timestamp QueueFacts computes, and
// the server folds a dedup key or fact id it already holds, so a
// re-send never duplicates.
//
// A row whose stored timestamp can't be parsed is left out and counted
// in unreadable, so one bad row doesn't hide the rest.
func (s *SyncedMemoryDB) Unpushed(stamp string) (_ []types.Fact, unreadable int, err error) {
	facts, unreadable, err := s.local.Store.AllReadable()
	if err != nil {
		return nil, unreadable, fmt.Errorf("sync: read local facts: %w", err)
	}
	// A candidate whose computed key another local row already holds
	// (typically the copy an own-root pull brought back) is synced:
	// MarkDedupKey can never store the key on it, since the key is
	// taken, so without this check it would be listed on every run.
	// A key already in the push queue is on its way: listing it again
	// would call a fact stranded that a drain is about to send.
	held, err := s.queue.Keys()
	if err != nil {
		return nil, unreadable, fmt.Errorf("sync: read push queue: %w", err)
	}
	for _, f := range facts {
		if f.DedupKey != "" {
			held[f.DedupKey] = true
		}
	}
	// A local-only project's memory stays on this machine.
	localOnly := projects.LoadLocalOnly()
	var out []types.Fact
	for _, f := range facts {
		if f.DedupKey == "" && UploadableFact(f, s.account, stamp) && types.CheckFactSize(f.Content) == nil && !localOnly.Has(f.Project) &&
			!held[ComputeDedupKey(f.Content, f.CallerUser, f.Timestamp)] {
			out = append(out, f)
		}
	}
	return out, unreadable, nil
}

// QueueFacts queues local facts for push the way InsertFact queues a
// write: id, metadata, and a dedup key computed as InsertFact would.
// The local facts are immutable and stay as they are. The queue folds
// a key it already holds; returns how many facts were newly queued.
func (s *SyncedMemoryDB) QueueFacts(facts []types.Fact) (int, error) {
	queued := 0
	for _, f := range facts {
		meta := make(map[string]string, len(f.Metadata)+5)
		for k, v := range f.Metadata {
			meta[k] = v
		}
		if f.CallerUser != "" {
			meta["caller_user"] = f.CallerUser
		}
		if f.CallerAgent != "" {
			meta["caller_agent"] = f.CallerAgent
		}
		if f.Project != "" {
			meta["project"] = f.Project
		}
		if f.DedupKey == "" {
			f.DedupKey = ComputeDedupKey(f.Content, f.CallerUser, f.Timestamp)
		}
		meta["dedup_key"] = f.DedupKey
		meta["id"] = string(f.ID)
		f.Metadata = meta
		id, err := s.queue.Append(f)
		if err != nil {
			return queued, fmt.Errorf("sync: queue %s: %w", f.ID, err)
		}
		if id > 0 {
			queued++
		}
	}
	return queued, nil
}
