package sharing

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/types"
)

// DeleteResult reports what Delete did with each requested fact.
type DeleteResult struct {
	// Deleted lists facts removed from the local store (and, in hosted
	// mode, from the user's own server root, best-effort).
	Deleted []string
	// NotFound lists ids the local store does not hold.
	NotFound []string
	// Retracted maps each shared space to the ids unshared from it
	// before deletion — the space's audience drops them on next sweep.
	// In hosted mode an own project appears here when this machine's
	// ledger recorded sharing the fact into it; the server's delete
	// retracts it from every shared own project, listed or not.
	Retracted map[string][]string
	// Kept maps an id to the spaces still holding it that the caller
	// cannot write. Such a fact is retracted from every space the caller
	// CAN write but not deleted: deleting it locally would be undone by
	// the next sweep of the read-only space.
	Kept map[string][]string
}

// Delete forgets facts everywhere the caller has authority over them.
// A fact placed in a shared space is first unshared from that space,
// which writes the unshare event subscribers consume — a plain delete
// would leave every pulled copy in place. Scope is write access, not
// authorship (the trusted-group model): any writer may retract any fact
// from a space, and nobody may retract from a space they can only read.
// The server arbitrates write access, so a foreign space refusing the
// retraction as read-only (permissions.IsReadOnlyRefusal) is how a
// read-only space is detected; any other refusal is a hard error.
//
// Deletion is modeled as removing every membership the caller can
// remove, the root included: the bytes go only when no space the caller
// can read still holds the fact. Retraction runs before deletion, so a
// failure part-way leaves a fact retracted but present — never deleted
// here yet still visible to a space's audience.
//
// Which own projects are shared is known for certain only where the
// grants live. Local-only, that is this machine (.permissions.json),
// and Delete retracts from them itself. With a hosted remote the grants
// live on the server, and the server's delete_memory retracts the fact
// from every shared project of the user's root before deleting it — so
// Delete retracts only from foreign spaces (other users' roots, which
// the user's own delete does not reach) and leaves own projects to the
// server, whatever this machine's grant mirror says.
//
// The delete event that carries a delete to the user's other machines
// (sync.ApplyDeleteEvents) is written by whichever store is the root:
// the server in hosted mode; this store otherwise.
func (p Publisher) Delete(factIDs []string) (DeleteResult, error) {
	res := DeleteResult{Retracted: map[string][]string{}, Kept: map[string][]string{}}

	var present []string
	seen := map[string]bool{}
	dedupKeys := map[string]string{}
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range factIDs {
			if seen[id] {
				continue // a repeated id would fail its own second retraction
			}
			seen[id] = true
			if f, err := memDB.Store.Get(types.FactID(id)); err == nil && f != nil {
				present = append(present, id)
				dedupKeys[id] = f.DedupKey
			} else {
				res.NotFound = append(res.NotFound, id)
			}
		}
	})

	sharesOf, err := p.sharesOfAll(present)
	if err != nil {
		return res, fmt.Errorf("find spaces holding the facts: %w", err)
	}
	_, hosted := defaultRemote()
	bySpace := map[string][]string{}
	for _, id := range present {
		for _, m := range sharesOf[id] {
			if _, _, foreign := permissions.ParseProjectRef(m.Project); hosted && !foreign {
				continue // the server retracts own projects on delete
			}
			bySpace[m.Project] = append(bySpace[m.Project], id)
		}
	}
	spaces := make([]string, 0, len(bySpace))
	for s := range bySpace {
		spaces = append(spaces, s)
	}
	sort.Strings(spaces)

	for _, space := range spaces {
		ids := bySpace[space]
		if _, err := p.Unshare(ids, space); err != nil {
			if permissions.IsReadOnlyRefusal(err) {
				for _, id := range ids {
					res.Kept[id] = append(res.Kept[id], space)
				}
				continue
			}
			return res, fmt.Errorf("retract from %s before deleting: %w (nothing deleted)", space, err)
		}
		res.Retracted[space] = ids
	}

	var toDelete []types.FactID
	for _, id := range present {
		if len(res.Kept[id]) == 0 {
			toDelete = append(toDelete, types.FactID(id))
		}
	}

	// Hosted: the server first, loudly. Its delete is what retracts the
	// facts from the user's shared projects, so a delete it never saw
	// must not happen locally either — that would leave the fact with
	// every subscriber and on the server, with nothing left on this
	// machine to retry from. Only ids the server confirmed are deleted
	// below; the rest stay put, and a retry picks them up.
	var serverErr error
	requested := len(toDelete)
	if hosted {
		// Withdraw not-yet-pushed copies first, so a later drain cannot
		// resurrect the fact; the server delete after it also removes a
		// copy a concurrent drain sent. The server not holding a fact yet
		// is no error — it deletes what it has.
		requeue, err := p.withdrawQueued(toDelete, dedupKeys)
		if err != nil {
			return res, fmt.Errorf("withdraw queued pushes before deleting: %w (nothing deleted; retry the delete)", err)
		}
		var confirmed int
		confirmed, serverErr = p.deleteOnServer(toDelete)
		requeue(toDelete[confirmed:])
		toDelete = toDelete[:confirmed]
		if err := p.recordServerRetractions(&res, toDelete); err != nil && serverErr == nil {
			serverErr = fmt.Errorf("the share ledger update failed: %w", err)
		}
	}

	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return res, err
	}
	defer memDB.Close()
	// A replica's retraction may already have removed its bytes (last
	// membership gone), so an id missing here still counts as deleted.
	for _, id := range toDelete {
		if _, err := memDB.Delete(id); err != nil {
			return res, fmt.Errorf("delete: %w", err)
		}
		res.Deleted = append(res.Deleted, string(id))
	}
	if !hosted {
		// This store is the root, which another machine may sync from
		// (a local server reached over HTTP): record the delete in its
		// fact stream, as a hosted server does, so that machine's pull
		// drops its copies too.
		for _, ev := range DeleteEventFacts(p.ActorUser, res.Deleted) {
			if _, err := memDB.InsertFact(ev); err != nil {
				return res, fmt.Errorf("record the delete for other machines: %w", err)
			}
		}
	}
	if err := memDB.Save(); err != nil {
		return res, fmt.Errorf("save: %w", err)
	}
	if serverErr != nil {
		return res, fmt.Errorf("delete on the server: %w (deleted %d of %d fact(s); the rest are untouched here and on the server, so retry the delete)", serverErr, len(res.Deleted), requested)
	}
	return res, nil
}

// SharedElsewhere reports which of factIDs a share placed somewhere:
// the ones a shared space other than their own project holds. A fact's
// own project doesn't count, even when it is shared with a group: a
// fact minted there (a redaction stand-in, a narrated line) is in it
// from birth, not because anyone shared it.
func (p Publisher) SharedElsewhere(factIDs []string) (map[string]bool, error) {
	out := map[string]bool{}
	if len(factIDs) == 0 {
		return out, nil
	}
	sharesOf, err := p.sharesOfAll(factIDs)
	if err != nil {
		return nil, fmt.Errorf("find spaces holding the facts: %w", err)
	}
	home := map[string]string{}
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for id := range sharesOf {
			if f, err := memDB.Store.Get(types.FactID(id)); err == nil && f != nil {
				home[id] = f.Project
			}
		}
	})
	for id, ms := range sharesOf {
		for _, m := range ms {
			if h, ok := home[id]; !ok || m.Project != h {
				out[id] = true
				break
			}
		}
	}
	return out, nil
}

// DeleteUnshared deletes the facts among factIDs that no share placed
// anywhere (see SharedElsewhere), and reports the ones it left because
// one did: unlike Delete, it never pulls a share back. A deleted fact
// leaves its own project too, as with Delete.
func (p Publisher) DeleteUnshared(factIDs []string) (deleted, kept []string, err error) {
	if len(factIDs) == 0 {
		return nil, nil, nil
	}
	shared, err := p.SharedElsewhere(factIDs)
	if err != nil {
		return nil, nil, err
	}
	var free []string
	for _, id := range factIDs {
		if shared[id] {
			kept = append(kept, id)
		} else {
			free = append(free, id)
		}
	}
	if len(free) == 0 {
		return nil, kept, nil
	}
	res, err := p.Delete(free)
	return res.Deleted, kept, err
}

// deleteOnServer deletes facts from the user's server root in batches,
// returning how many leading ids the server confirmed before any
// failure. The server's delete retracts each fact from the user's
// shared projects before removing it.
func (p Publisher) deleteOnServer(ids []types.FactID) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	r, _ := defaultRemote()
	conn, _, cancel, err := dialRemote(r, p.ActorUser)
	if err != nil {
		return 0, err
	}
	defer cancel()
	defer conn.Close()
	done := 0
	for done < len(ids) {
		batch := ids[done:min(done+deleteBatch, len(ids))]
		ctx, cancelBatch := context.WithTimeout(context.Background(), 30*time.Second)
		err := conn.DeleteFacts(ctx, batch)
		cancelBatch()
		if err != nil {
			return done, err
		}
		done += len(batch)
	}
	return done, nil
}

// withdrawQueued removes the facts' rows from the pending push queue and
// returns a function that re-queues the rows of the ids passed to it —
// the facts a failed server delete leaves in place, which must still
// push. An error means nothing was withdrawn and nothing may be deleted:
// the next push would restore a deleted fact on the server.
func (p Publisher) withdrawQueued(ids []types.FactID, dedupKeys map[string]string) (func([]types.FactID), error) {
	noop := func([]types.FactID) {}
	if len(ids) == 0 {
		return noop, nil
	}
	q, err := pending.Open(filepath.Join(p.Root, "pending"))
	if err != nil {
		return nil, err
	}
	var keys []string
	for _, id := range ids {
		keys = append(keys, dedupKeys[string(id)])
	}
	removed, err := q.Remove(ids, keys)
	if err != nil || len(removed) == 0 {
		q.Close()
		return noop, err
	}
	return func(kept []types.FactID) {
		defer q.Close()
		var keptKeys []string
		for _, id := range kept {
			keptKeys = append(keptKeys, dedupKeys[string(id)])
		}
		if err := q.Restore(removed, kept, keptKeys); err != nil {
			fmt.Fprintf(os.Stderr, "warning: re-queue pushes of facts left undeleted: %v\n", err)
		}
	}, nil
}

// deleteBatch bounds one remote delete_memory call's id list.
const deleteBatch = 500

// recordServerRetractions closes this user's ledger publications of
// just-deleted facts into their own projects: the server retracted
// those when it deleted the facts, and an entry left active would keep
// reporting the fact as shared (and block re-sharing a redacted source
// into the same target). Each closed target is reported as retracted.
func (p Publisher) recordServerRetractions(res *DeleteResult, serverDeleted []types.FactID) error {
	if len(serverDeleted) == 0 {
		return nil
	}
	if _, err := os.Stat(shares.Path(p.Root)); err != nil {
		return nil // never shared from this machine: nothing to close
	}
	deleted := make(map[string]bool, len(serverDeleted))
	for _, id := range serverDeleted {
		deleted[string(id)] = true
	}
	ledger, err := shares.Open(p.Root)
	if err != nil {
		return err
	}
	defer ledger.Close()
	active, err := ledger.ActiveShares()
	if err != nil {
		return err
	}
	for _, e := range active {
		if e.Action != shares.ActionPublish || e.Unit != shares.UnitFact || !deleted[e.Selector] {
			continue
		}
		if _, _, foreign := permissions.ParseProjectRef(e.Target); foreign {
			continue // retracted above, which wrote its own revoke
		}
		if _, err := ledger.Append(shares.Entry{
			ActorUser:  p.ActorUser,
			ActorAgent: p.ActorAgent,
			Action:     shares.ActionRevoke,
			Unit:       shares.UnitFact,
			Selector:   e.Selector,
			Target:     e.Target,
			Refs:       snippetRefs(e.Refs["snippet"]),
			Note:       "retracted by the server on delete",
		}); err != nil {
			return err
		}
		if !slices.Contains(res.Retracted[e.Target], e.Selector) {
			res.Retracted[e.Target] = append(res.Retracted[e.Target], e.Selector)
		}
	}
	return nil
}

// Notes renders what a delete did beyond deleting: one line per space
// facts were retracted from, and one warning per fact kept because a
// space the caller can only read still holds it. Callers show them even
// when Delete fails part-way, since retractions already made are final.
func (r DeleteResult) Notes() (retracted, kept []string) {
	spaces := make([]string, 0, len(r.Retracted))
	for s := range r.Retracted {
		spaces = append(spaces, s)
	}
	sort.Strings(spaces)
	for _, s := range spaces {
		retracted = append(retracted, fmt.Sprintf("Retracted %d fact(s) from %s; its readers drop them on their next sync.", len(r.Retracted[s]), s))
	}
	ids := make([]string, 0, len(r.Kept))
	for id := range r.Kept {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		kept = append(kept, fmt.Sprintf("Kept %s: still in %s, which you can only read; ask the space's owner to remove it.", id, strings.Join(r.Kept[id], ", ")))
	}
	return retracted, kept
}

func snippetRefs(snippet string) map[string]string {
	if snippet == "" {
		return nil
	}
	return map[string]string{"snippet": snippet}
}
