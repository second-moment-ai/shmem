// Package sync implements the local-first / pull-on-read architecture
// for hosted-mode shmem. Local SQLite is canonical for reads; writes
// land locally first and are pushed to the remote asynchronously via
// a pending queue. Reads pull remote-since-last-sync before answering.
//
// Airplane mode: writes accumulate in the queue, reads serve from
// local. Next online invocation drains the queue and pulls fresh
// state. Issue #113.
package sync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/pending"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// SyncedMemoryDB wraps a local *db.MemoryDB with hosted-mode sync.
// Drop-in for the write path (Insert, InsertFact); other MemoryDB
// methods are accessed via .Local().
type SyncedMemoryDB struct {
	local  *db.MemoryDB
	remote *remotedb.RemoteMemoryDB
	queue  *pending.Queue
	state  *State

	// refused is set when Remote is nil because the remote refused
	// this client's credentials or its sign-in has ended (IsRefusal),
	// as opposed to being unreachable. Pulls and pushes report it instead of
	// treating the remote as offline.
	refused error
	// dialErr is why dialing Remote failed otherwise (see Unreachable).
	dialErr error

	// account is the cached account identity for this remote (from a
	// previous whoami/push/pull; "" when never learned). Used to stamp
	// owner_user at write time so owner filters don't drift from the
	// account between migrate-owner-identity runs.
	account string

	// pushTimeout caps the in-line remote-push attempt on Insert.
	// Hooks block on this; default 500ms.
	pushTimeout time.Duration
	// pullTimeout caps the remote pull on PullThenRead; default 2s.
	pullTimeout time.Duration

	mu sync.Mutex // serializes State writes

	// lockHeld is set while this orchestrator holds the cross-process
	// sync lock (guarded by mu).
	lockHeld bool
}

// Config wires the storage primitives. Remote may be nil — that's the
// "offline at startup" case; writes still queue, pushes skip.
type Config struct {
	Local  *db.MemoryDB
	Remote *remotedb.RemoteMemoryDB
	Queue  *pending.Queue
	State  *State

	PushTimeout time.Duration // override default 500ms
	PullTimeout time.Duration // override default 2s

	// Account is the cached account identity for this remote, usually
	// State.Account. Optional — empty preserves the store's
	// writer-is-owner fallback.
	Account string

	// DialErr is the error from dialing Remote when that failed. Only
	// a credential refusal (IsRefusal) changes behavior:
	// pulls and pushes return it rather than skipping as if offline.
	DialErr error
}

// New constructs a SyncedMemoryDB. Caller retains ownership of the
// underlying pieces; Close does NOT close them.
func New(cfg Config) (*SyncedMemoryDB, error) {
	if cfg.Local == nil {
		return nil, fmt.Errorf("sync: Local is required")
	}
	if cfg.Queue == nil {
		return nil, fmt.Errorf("sync: Queue is required")
	}
	if cfg.State == nil {
		return nil, fmt.Errorf("sync: State is required")
	}
	pushT := cfg.PushTimeout
	if pushT == 0 {
		pushT = 500 * time.Millisecond
	}
	pullT := cfg.PullTimeout
	if pullT == 0 {
		pullT = 2 * time.Second
	}
	var refused, dialErr error
	if cfg.Remote == nil {
		if IsRefusal(cfg.DialErr) {
			refused = cfg.DialErr
		} else {
			dialErr = cfg.DialErr
		}
	}
	return &SyncedMemoryDB{
		refused:     refused,
		dialErr:     dialErr,
		local:       cfg.Local,
		remote:      cfg.Remote,
		queue:       cfg.Queue,
		state:       cfg.State,
		account:     cfg.Account,
		pushTimeout: pushT,
		pullTimeout: pullT,
	}, nil
}

// Refused returns the remote's refusal of this client's credentials
// (see IsRefusal), or nil when the remote accepted them or was never
// reached.
func (s *SyncedMemoryDB) Refused() error { return s.refused }

// Unreachable returns why there is no connection to the remote, when
// dialing it failed for a reason other than a refusal (see Refused),
// such as the server not answering; nil when connected. Pulls and
// pushes skip as if offline then, leaving writes queued.
func (s *SyncedMemoryDB) Unreachable() error {
	if s.remote != nil || s.refused != nil {
		return nil
	}
	if s.dialErr == nil {
		return errors.New("sync: no connection to the remote")
	}
	return s.dialErr
}

// Queued is how many writes wait in the push queue.
func (s *SyncedMemoryDB) Queued() (int, error) {
	st, err := s.queue.Stats()
	return st.Pending, err
}

// IsRefusal reports whether err means the remote will not accept this
// machine until it signs in again: the server answered 401
// (remotedb.ErrUnauthorized), or the signed-in session has ended so no
// token could be sent (remotes.ErrSignedOut). Unlike a network failure,
// waiting does not fix it.
func IsRefusal(err error) bool {
	return errors.Is(err, remotedb.ErrUnauthorized) || errors.Is(err, remotes.ErrSignedOut)
}

// Account returns the cached account identity ("" if never learned).
func (s *SyncedMemoryDB) Account() string { return s.account }

// RefreshAccount asks the remote which account the token authenticates
// as and persists it in the sync state, so short-lived writers (the
// capture hooks especially) can stamp owner_user on later inserts
// without a network call. Best-effort: no-op when offline, and a
// failure leaves the previous cache in place.
func (s *SyncedMemoryDB) RefreshAccount(ctx context.Context) (string, error) {
	if s.remote == nil {
		return "", nil
	}
	account, err := s.remote.Account(ctx)
	if err != nil || account == "" {
		return "", err
	}
	s.account = account
	s.mu.Lock()
	current := s.state.Account
	s.mu.Unlock()
	if current == account {
		return account, nil
	}
	// Persist under the sync lock, whose acquisition reloads the state:
	// this process's copy may predate cursors another process's sync
	// saved since, and writing it back would rewind them. When this
	// orchestrator already holds the lock (called from inside a locked
	// pull) the copy is current and is written as-is — taking the lock
	// again would wait on ourselves. A sync elsewhere that outlasts the
	// short wait leaves the account cached in memory only; the next
	// refresh persists it.
	if !s.holdsSyncLock() {
		lctx, cancel := context.WithTimeout(ctx, 2*time.Second)
		release, lerr := s.acquireSyncLock(lctx, true)
		cancel()
		if lerr != nil {
			return account, nil
		}
		defer release()
	}
	s.mu.Lock()
	s.state.Account = account
	_ = s.state.Save()
	s.mu.Unlock()
	return account, nil
}

// Local returns the underlying local MemoryDB. Read-path callers
// (Recall, Ask) that don't need remote awareness can fall back to
// this directly.
func (s *SyncedMemoryDB) Local() *db.MemoryDB { return s.local }

// InsertFact is the canonical write entry. Local insert preserves
// the full Fact shape (typed Project, Scope, CallerUser, etc.); the
// queued copy carries those same fields through to the remote via
// metadata. An empty fact.DedupKey is computed (see prepare).
func (s *SyncedMemoryDB) InsertFact(fact types.Fact) (types.FactID, error) {
	id, _, err := s.InsertFactWithLog(fact, nil)
	return id, err
}

// InsertFactWithLog is InsertFact with a local usage row written in the
// fact's local transaction (see db.MemoryDB.InsertFactWithLog). The usage
// row stays local: only the fact is queued.
func (s *SyncedMemoryDB) InsertFactWithLog(fact types.Fact, logFn store.LogFn) (types.FactID, bool, error) {
	s.prepare(&fact)
	factID, logged, err := s.local.InsertFactWithLog(fact, logFn)
	if err != nil {
		return "", false, fmt.Errorf("sync: local insert: %w", err)
	}
	s.enqueue(fact)
	s.pushAfterWrite()
	return factID, logged, nil
}

// InsertBatch is InsertFact for many facts: one local transaction
// (db.MemoryDB.InsertBatch, which skips oversized facts), every
// inserted fact queued, then one push attempt.
func (s *SyncedMemoryDB) InsertBatch(facts []types.Fact) ([]types.FactID, error) {
	for i := range facts {
		s.prepare(&facts[i])
	}
	ids, err := s.local.InsertBatch(facts)
	if err != nil {
		return nil, fmt.Errorf("sync: local insert batch: %w", err)
	}
	inserted := make(map[types.FactID]bool, len(ids))
	for _, id := range ids {
		inserted[id] = true
	}
	for _, f := range facts {
		if inserted[f.ID] {
			s.enqueue(f)
		}
	}
	s.pushAfterWrite()
	return ids, nil
}

// prepare fills the defaults and sync fields a write carries, locally
// and in its queued copy.
func (s *SyncedMemoryDB) prepare(fact *types.Fact) {
	if fact.Timestamp.IsZero() {
		fact.Timestamp = time.Now()
	}
	if fact.Metadata == nil {
		fact.Metadata = make(map[string]string)
	}
	if fact.ID == "" {
		fact.ID = types.NewFactID()
	}

	// Mirror typed fields into metadata so the queue → remote push
	// path (which only sees metadata) preserves them.
	if fact.CallerUser != "" {
		fact.Metadata["caller_user"] = fact.CallerUser
	}
	if fact.CallerAgent != "" {
		fact.Metadata["caller_agent"] = fact.CallerAgent
	}
	if fact.Project != "" {
		fact.Metadata["project"] = fact.Project
	}

	// Stamp the canonical owner at write time when the account identity
	// is known (cached by a previous whoami/push/pull against this
	// remote). Without it the store's writer-is-owner fallback leaves
	// owner_user device-qualified, so owner filters (--mine) drift from
	// the account until the next migrate-owner-identity run.
	if fact.OwnerUser == "" && s.account != "" {
		fact.OwnerUser = s.account
	}

	// Deterministic over (content, caller, ns timestamp). Same fact
	// replayed from the queue (or pulled back via list_facts_since)
	// folds into one server row. A key the caller already chose (an
	// idempotent add_memory retry) is kept.
	if fact.DedupKey == "" {
		fact.DedupKey = ComputeDedupKey(fact.Content, fact.CallerUser, fact.Timestamp)
	}
	fact.Metadata["dedup_key"] = fact.DedupKey
}

// enqueue queues a locally inserted fact for push. The fact id rides
// the queued copy's metadata — one id per fact on every database it
// reaches — added only to the copy, so locally-persisted metadata
// stays clean (a stored "id" key would leak into QA attribution
// rendering). Queue failure doesn't fail the write; the local insert
// already succeeded.
func (s *SyncedMemoryDB) enqueue(fact types.Fact) {
	meta := make(map[string]string, len(fact.Metadata)+1)
	for k, v := range fact.Metadata {
		meta[k] = v
	}
	meta["id"] = string(fact.ID)
	fact.Metadata = meta
	// A local-only project's memory stays on this machine.
	if scope.StaysLocal(fact.Project) {
		return
	}
	_, _ = s.queue.Append(fact)
}

// pushAfterWrite is the fire-and-forget remote push after a write.
// Skipped when offline-at-startup (remote nil); the queue keeps the
// writes for the next invocation.
func (s *SyncedMemoryDB) pushAfterWrite() {
	if s.remote == nil {
		if s.refused != nil {
			remotes.WarnSignedOut(s.state.RemoteURL, false)
		}
		return
	}
	pushCtx, cancel := context.WithTimeout(context.Background(), s.pushTimeout)
	defer cancel()
	s.tryDrainBest(pushCtx)
}

// Insert mirrors db.MemoryDB.Insert's signature.
func (s *SyncedMemoryDB) Insert(content string, source types.Source, ts time.Time, metadata map[string]string) (types.FactID, error) {
	if metadata == nil {
		metadata = make(map[string]string)
	}
	return s.InsertFact(types.Fact{
		Content:     content,
		Source:      source,
		Timestamp:   ts,
		CallerUser:  metadata["caller_user"],
		CallerAgent: metadata["caller_agent"],
		Project:     metadata["project"],
		Metadata:    metadata,
	})
}

// PullPageStats describes one page of a pull operation. Passed to the
// optional PullOptions.OnPage callback so CLI front-ends can render
// progress; pre-v0.2.2 had no progress signal at all (a bug report
// asked for "page number, batch size, cursor, sent/skipped/failed
// counts").
type PullPageStats struct {
	Page     int       // 1-indexed page number within this pull
	Fetched  int       // facts the server returned this page
	Imported int       // facts inserted into local DB this page
	Deduped  int       // facts skipped because dedup_key matched an existing row
	Cursor   time.Time // newest fact timestamp seen after this page
	HasMore  bool      // server indicated more pages remain
	// Machines names the machines the page's facts were written on
	// (types.Fact.Machine), in first-seen order.
	Machines []string
}

// PullOptions parameterizes PullThenRead. Variadic + optional so the
// lazy pull-on-read hook can call PullThenRead(ctx) unchanged.
type PullOptions struct {
	OnPage func(PullPageStats) // optional per-page progress callback
	// Wait makes a pull that finds another sync in progress wait for
	// it (until ctx ends) instead of returning ErrSyncBusy at once.
	// Set by the explicit `shmem pull`; background and pre-read
	// callers skip.
	Wait bool
	// OnWait, when set, is called once if the pull has to wait.
	OnWait func()
	// OnImport, when set, is called with each fact the pull adds to
	// the local store.
	OnImport func(types.Fact)
}

// PullThenRead pulls remote facts that this client doesn't have yet
// and updates the sync state. Callers invoke this before every read
// (with a tight ctx, e.g. 10s) and also via `shmem pull` (with a
// long ctx, e.g. 10min). Non-fatal on network failure — the read
// proceeds against local state. No-op when Remote is nil because it
// was unreachable; when the remote refused the credentials, returns
// that refusal (see Refused).
//
// Pages through hasMore until either:
//   - the server reports no more pages,
//   - the caller's context is cancelled/expired (the cursor still
//     advances after every successful page — partial progress sticks
//     and the next pull picks up where this one bailed),
//   - or a network error occurs (cursor advance from prior pages
//     stays committed; only the failing page's facts are missed).
//
// Cursor persistence after each page is the load-bearing change from
// the pre-v0.2.2 implementation. Previously this method fetched
// exactly one page and ignored hasMore, leaving any client more than
// 1000 facts behind permanently out of sync unless an operator
// manually advanced ~/.shmem/.sync/state.json.
func (s *SyncedMemoryDB) PullThenRead(ctx context.Context, opts ...PullOptions) error {
	if s.remote == nil {
		if s.refused != nil {
			return fmt.Errorf("sync: pull: %w", s.refused)
		}
		return nil
	}
	// A scoped machine whose list can't be read doesn't know what it
	// may take. Wait for the list instead of walking past the account's
	// memory as if none of it were wanted: the cursor stays where it is,
	// and the next pull after the list is back picks up from there.
	if scope.LoadLocal().Unusable() {
		return nil
	}
	var opt PullOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	onPage := opt.OnPage

	// One sync at a time across processes (see refresh.go). Taking
	// the lock reloads the state, so the cursor below is current.
	release, err := s.acquireSyncLock(ctx, false)
	if err != nil && opt.Wait {
		if opt.OnWait != nil {
			opt.OnWait()
		}
		release, err = s.acquireSyncLock(ctx, true)
	}
	if err != nil {
		return err
	}
	defer release()

	s.mu.Lock()
	since := s.state.LastSync
	newest := since
	seq, floor, epoch := s.state.PullSeq, s.state.PullFloor, s.state.PullEpoch
	s.mu.Unlock()
	if since.IsZero() {
		// First sync: 30d catch-up window. Going further back risks
		// pulling the whole server DB on a fresh client.
		since = time.Now().Add(-30 * 24 * time.Hour)
	}
	// Page by the server's arrival order, which the writing machines'
	// clocks cannot skew. The first such walk starts at the beginning,
	// floored at the timestamp cursor, so a machine switching cursors
	// does not download everything again; the floor keeps the cursor's
	// own second, where facts written after the last pull could hide.
	var cursor int64
	if seq != nil {
		cursor = *seq
	} else {
		floor = walkFloor(since)
	}
	byArrival := true

	const pageSize = 1000
	for page := 1; ; page++ {
		// Honor the caller's ctx directly. Pre-v0.2.2 wrapped this
		// in a 2-second internal deadline that made even single-page
		// pulls fail on Cloudflare Tunnel / WARP routes (~3-5s RTT).
		var (
			facts    []types.Fact
			hasMore  bool
			next     int64
			gotEpoch string
			err      error
		)
		if byArrival {
			facts, next, gotEpoch, hasMore, err = s.remote.ListFactsArrivedAfter(ctx, cursor, floor, pageSize, "")
			if errors.Is(err, remotedb.ErrNoArrivalCursor) {
				// A server that predates the arrival cursor: page by
				// fact timestamp, as it can.
				byArrival = false
				facts, hasMore, err = s.remote.ListFactsSince(ctx, since, pageSize, "")
			} else if err == nil && cursor > 0 && ((epoch != "" && gotEpoch != "" && gotEpoch != epoch) || next < cursor) {
				// The cursor is from a store the server has since
				// replaced: its arrival sequence has another epoch, or
				// (from a server that names none) ends before the
				// cursor. Walk the new one from the start, floored at
				// the newest fact this machine has seen.
				cursor, floor = 0, walkFloor(since)
				facts, next, gotEpoch, hasMore, err = s.remote.ListFactsArrivedAfter(ctx, cursor, floor, pageSize, "")
			}
		} else {
			facts, hasMore, err = s.remote.ListFactsSince(ctx, since, pageSize, "")
		}
		if err != nil {
			return fmt.Errorf("sync: pull: %w", err)
		}

		imported := 0
		deduped := 0
		// A scoped machine takes only the projects on its list
		// (internal/scope); the rest of the account stays off it.
		local := scope.LoadLocal()
		for _, f := range facts {
			// A delete or unsync event is applied below, not stored:
			// it is bookkeeping for this account's machines, not memory.
			if IsOwnRootEvent(f) {
				continue
			}
			if local.Unlisted(f.Project) {
				continue
			}
			// A fact id already present is the same fact (replication
			// preserves ids) — skip before InsertFact to avoid a
			// primary-key collision warning when the same fact also
			// arrives through the membership byte-fetch below or was
			// shared into this root by another writer.
			if f.ID != "" {
				if existing, _ := s.local.Store.Get(f.ID); existing != nil {
					deduped++
					continue
				}
			}
			// dedup_key is the canonical identity check; same key means
			// same fact regardless of which machine wrote it first.
			if f.DedupKey != "" {
				existing, _ := s.local.Store.FindByDedupKey(f.DedupKey)
				if existing != nil {
					deduped++
					continue
				}
			}
			// Replica marker: pull-imported bytes are refcounted by
			// membership; only facts authored on THIS machine are
			// immune to membership-driven deletion.
			if f.Metadata == nil {
				f.Metadata = map[string]string{}
			}
			f.Metadata[store.ViaKey] = store.ViaPull
			if _, ierr := s.local.InsertFact(f); ierr != nil {
				// One bad fact shouldn't abort the whole pull, but pre-v0.2.5
				// these were dropped completely silently. Warn so a corrupt
				// remote stream is at least visible.
				warn.Warnf("sync",
					"dropped one remote fact during pull (insert failed: %v)", ierr)
				continue
			}
			imported++
			if opt.OnImport != nil {
				opt.OnImport(f)
			}
		}

		// Retractions ride the fact stream as unshare events; apply
		// them so another machine's unshare converges here. Deletes
		// ride it as delete events, so another machine's delete does.
		// A delete event that could not be applied is not stored, so
		// the cursor stays before this page and the next pull retries
		// it (the page's facts dedup by id then).
		ApplyShareEvents(s.local, "", facts)
		if _, derr := s.applyPulledDeletes(ctx, facts); derr != nil {
			warn.Warnf("sync", "a fact deleted on another machine is still here; the next pull retries: %v", derr)
			break
		}

		// Persist the cursor *after every page*, before checking
		// hasMore — so if the next ListFactsSince call fails or the
		// caller's ctx expires, progress from this page survives.
		if byArrival {
			cursor = next
			if !hasMore {
				floor = time.Time{} // reached the end; no floor from here on
			}
			for _, f := range facts {
				if f.Timestamp.After(newest) {
					newest = f.Timestamp
				}
			}
			saved := cursor
			epoch = gotEpoch
			s.mu.Lock()
			s.state.PullSeq = &saved
			s.state.PullEpoch = epoch
			s.state.PullFloor = floor
			s.state.LastSync = newest
			_ = s.state.Save() // best-effort; lost state means longer next pull
			s.mu.Unlock()
		} else if len(facts) > 0 {
			latest := facts[len(facts)-1].Timestamp
			s.mu.Lock()
			s.state.LastSync = latest
			_ = s.state.Save() // best-effort; lost state means longer next pull
			s.mu.Unlock()
			since, newest = latest, latest
		}

		if onPage != nil {
			onPage(PullPageStats{
				Page:     page,
				Fetched:  len(facts),
				Imported: imported,
				Deduped:  deduped,
				Cursor:   newest,
				HasMore:  hasMore,
				Machines: machinesOf(facts),
			})
		}

		if !hasMore || len(facts) == 0 {
			break
		}

		// Re-check ctx between pages — lets the caller cancel mid-pull
		// without losing cursor progress (cursor already saved above).
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("sync: pull: %w", err)
		}
	}

	s.mu.Lock()
	s.state.PulledAt = time.Now()
	_ = s.state.Save()
	s.mu.Unlock()

	// Memberships sync on their own timeline: a share of an old fact
	// is a new membership row that the fact-time pull above never sees.
	s.pullOwnMemberships(ctx)

	// Shared projects sweep on the same read: a teammate's shares are
	// simply present when you look. Debounced inside.
	s.sweepSharedProjects(ctx)
	return nil
}

// walkFloor is the timestamp floor for an arrival walk that starts from
// the beginning of the server's store: facts stamped in the second of
// the newest fact this machine has seen, or later. It is capped at this
// machine's clock, since a fact dated in the future by a fast clock
// would otherwise put every correctly dated fact below the floor.
func walkFloor(since time.Time) time.Time {
	if now := time.Now(); since.After(now) {
		since = now
	}
	return since.Add(-time.Second)
}

// pullOwnMemberships pages the own-root membership stream from its
// cursor, mirroring rows into the local db. Best-effort — the fact
// pull above already succeeded and stands on its own.
func (s *SyncedMemoryDB) pullOwnMemberships(ctx context.Context) {
	s.mu.Lock()
	cursor := s.state.MembershipCursor
	s.mu.Unlock()
	if cursor.IsZero() {
		cursor = time.Unix(0, 0)
	}
	const pageSize = 1000
	for {
		rows, hasMore, err := s.remote.ListMembershipsSince(ctx, cursor, pageSize, "")
		if err != nil {
			return
		}
		// A scoped machine mirrors only the rows of projects on its list.
		// The page is done when the server's page is, however many rows
		// of it were kept.
		fetched := len(rows)
		local := scope.LoadLocal()
		kept := rows[:0:0]
		for _, m := range rows {
			if m.TS.After(cursor) {
				cursor = m.TS
			}
			if !local.Unlisted(m.Project) {
				kept = append(kept, m)
			}
		}
		rows = kept
		var missing []types.FactID
		for _, m := range rows {
			if existing, gerr := s.local.Store.Get(m.FactID); gerr != nil || existing == nil {
				missing = append(missing, m.FactID)
			}
		}
		// A membership can reference bytes the fact-time pull never
		// saw: a teammate shared an OLD fact into this root (its fact
		// timestamp predates the sync cursor). Fetch those explicitly,
		// like the shared-space sweep does.
		if len(missing) > 0 {
			pulled, gerr := s.remote.GetFacts(ctx, missing, "")
			if gerr == nil {
				for _, f := range pulled {
					f.Project = ""
					if f.Metadata == nil {
						f.Metadata = map[string]string{}
					}
					f.Metadata[store.ViaKey] = store.ViaPull
					_, _ = s.local.InsertFact(f)
				}
			}
		}
		for _, m := range rows {
			_, _ = s.local.Store.AddMembership(m.FactID, m.Project, m.Actor, m.TS)
		}
		s.mu.Lock()
		s.state.MembershipCursor = cursor
		_ = s.state.Save()
		s.mu.Unlock()
		if !hasMore || fetched == 0 {
			return
		}
	}
}

// Delete removes a fact locally and propagates the deletion to the remote.
// Local delete always wins; remote delete is best-effort (failure is logged
// but does not fail the call — the local delete has already committed).
func (s *SyncedMemoryDB) Delete(id types.FactID) (bool, error) {
	deleted, err := s.DeleteMany([]types.FactID{id})
	return len(deleted) > 0, err
}

// deleteBatchSize bounds one remote delete_memory call's id list.
const deleteBatchSize = 500

// DeleteMany is Delete for many facts: each is withdrawn from the pending
// queue and deleted locally, then the remote is told in batched calls
// rather than one round trip per fact. Withdrawal comes first so a
// failure there deletes nothing (the delete can be retried), and the
// remote delete comes after it so it also removes a copy a concurrent
// drain sent. Same contract as Delete — local wins, the remote is
// best-effort with a warning. Returns the ids deleted locally.
func (s *SyncedMemoryDB) DeleteMany(ids []types.FactID) ([]types.FactID, error) {
	keyOf := map[types.FactID]string{}
	var keys []string
	for _, id := range ids {
		if f, _ := s.local.Store.Get(id); f != nil && f.DedupKey != "" {
			keyOf[id] = f.DedupKey
			keys = append(keys, f.DedupKey)
		}
	}
	withdrawn, err := s.queue.Remove(ids, keys)
	if err != nil {
		return nil, fmt.Errorf("sync: withdraw queued pushes (nothing deleted): %w", err)
	}
	var deleted []types.FactID
	for i, id := range ids {
		ok, err := s.local.Delete(id)
		if err != nil {
			// The facts not deleted keep their queued pushes.
			var kept []string
			for _, k := range ids[i:] {
				kept = append(kept, keyOf[k])
			}
			if rerr := s.queue.Restore(withdrawn, ids[i:], kept); rerr != nil {
				warn.Warnf("sync", "re-queue pushes of facts left undeleted: %v", rerr)
			}
			return deleted, err
		}
		if ok {
			deleted = append(deleted, id)
		}
	}
	if s.remote == nil {
		return deleted, nil
	}
	for start := 0; start < len(deleted); start += deleteBatchSize {
		batch := deleted[start:min(start+deleteBatchSize, len(deleted))]
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		if rerr := s.remote.DeleteFacts(ctx, batch); rerr != nil {
			fmt.Fprintf(os.Stderr, "warning: remote delete failed for %d fact(s): %v (deleted locally)\n", len(batch), rerr)
		}
		cancel()
	}
	return deleted, nil
}

// FlushPending forces a drain pass against the remote. Used by
// `shmem push` and during normal CLI invocation as part of the
// fire-and-forget post-write attempt. Returns the drain result so
// CLI commands can show counters; production hot paths usually
// ignore the result.
//
// No-op when Remote is nil (offline-at-startup); next online
// invocation drains the accumulated queue. A remote that refused the
// credentials returns that refusal instead (see Refused); the queue
// keeps every write for after the next login.
//
// Optional pending.DrainOptions (e.g. OnProgress callback) pass
// through to the underlying queue.Drain — useful for CLI front-ends
// that want inline progress output without instrumenting the
// orchestrator.
func (s *SyncedMemoryDB) FlushPending(ctx context.Context, opts ...pending.DrainOptions) (pending.DrainResult, error) {
	if s.remote == nil {
		if s.refused != nil {
			return pending.DrainResult{}, fmt.Errorf("sync: push: %w", s.refused)
		}
		return pending.DrainResult{}, nil
	}
	// Writes queued before their project left a scoped machine's list
	// (or before the machine was scoped) are withdrawn, not sent: the
	// list is checked when a write queues, and may have changed since.
	// With no usable list nothing is known to be wanted: the queue waits.
	local := scope.LoadLocal()
	if local.Unusable() {
		return pending.DrainResult{}, nil
	}
	if local.Scoped() {
		if queued, err := s.queue.Projects(); err == nil {
			for _, p := range queued {
				if local.Unlisted(p) {
					_, _ = s.queue.RemoveProject(p)
				}
			}
		}
	}
	var opt pending.DrainOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	opt.Retract = func(c context.Context, f types.Fact) error {
		id := types.FactID(f.Metadata["id"])
		if id == "" {
			return nil // queued before ids rode the queue: nothing to address
		}
		c, cancel := context.WithTimeout(context.WithoutCancel(c), 5*time.Second)
		defer cancel()
		return s.remote.DeleteFact(c, id)
	}
	return s.queue.Drain(ctx, func(c context.Context, f types.Fact) error {
		// InsertFact carries the fact's id so replication preserves
		// identity — the same fact id on every database it reaches.
		if _, err := s.remote.InsertFact(f); err != nil {
			return err
		}
		// A fact queued without its key stored locally (push --stranded)
		// now reads as pushed. A no-op for facts written through
		// InsertFact, which store the key at write time; best-effort, as
		// an unmarked fact only re-sends, which the server folds.
		if id := f.Metadata["id"]; id != "" {
			_, _ = s.local.Store.MarkDedupKey(types.FactID(id), f.DedupKey)
		}
		return nil
	}, opt)
}

// tryDrainBest is the fire-and-forget post-write attempt. Failures here
// are non-fatal (the queue still holds the fact and the next push retries),
// but we surface them as a one-shot warning so a remote that's been
// unreachable for a while doesn't go entirely unnoticed.
func (s *SyncedMemoryDB) tryDrainBest(ctx context.Context) {
	if _, err := s.FlushPending(ctx); err != nil {
		warn.Warnf("sync",
			"background push to remote failed (queued locally, will retry): %v", err)
	}
}

// ComputeDedupKey returns a stable hex identifier for
// (content, caller, ns timestamp). Inputs MUST be the same at queue
// time and replay time — caller-side normalization (whitespace etc)
// happens before this, not inside.
func ComputeDedupKey(content, caller string, ts time.Time) string {
	h := sha256.New()
	h.Write([]byte(content))
	h.Write([]byte{0})
	h.Write([]byte(caller))
	h.Write([]byte{0})
	h.Write([]byte(ts.Format(time.RFC3339Nano)))
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// State tracks where this client is in the sync timeline. Persisted
// to disk; lost state is non-fatal (30d catch-up window kicks in).
// Changing RemoteURL resets the cursor — don't carry it across
// servers.
type State struct {
	// LastSync is the newest fact timestamp the own-root pull has seen.
	// It is the pull cursor only against a server that predates PullSeq.
	LastSync  time.Time `json:"last_sync"`
	RemoteURL string    `json:"remote_url,omitempty"`

	// PulledAt is when a pull from this remote last finished, by this
	// machine's clock. LastSync is a cursor in fact time; this is what
	// "synced 2 min ago" reports.
	PulledAt time.Time `json:"pulled_at,omitempty"`
	// PullSeq is the own-root pull's cursor: the server's arrival order
	// (list_facts_since after_seq), immune to the writing machines'
	// clocks. Nil until the first pull from a server that supports it.
	PullSeq *int64 `json:"pull_seq,omitempty"`
	// PullEpoch identifies the server store PullSeq counts arrivals in
	// (list_facts_since seq_epoch); a different epoch means the store
	// was replaced and the walk starts over. "" when the server does
	// not say.
	PullEpoch string `json:"pull_epoch,omitempty"`
	// PullFloor, while set, limits the arrival walk to facts stamped
	// after it: a fresh machine's catch-up window, or the timestamp
	// cursor a machine had before PullSeq, so switching cursors does
	// not download everything again. Cleared once a walk reaches the
	// end of the server's facts.
	PullFloor time.Time `json:"pull_floor,omitzero"`

	// Account caches the account identity the remote authenticates this
	// client as (learned via whoami). URL-keyed like the cursor: a
	// remote change drops it. Lets write paths stamp owner_user without
	// a per-process network call.
	Account string `json:"account,omitempty"`

	// People caches display names by account for the people this
	// account can see in its groups, from the remote's people tool.
	// Local surfaces name people with it; it is refreshed with each
	// shared-space sweep.
	People map[string]string `json:"people,omitempty"`

	// MembershipCursor tracks the own-root membership pull. Shares of
	// OLD facts create NEW membership rows, so fact-time cursors miss
	// them — memberships sync on their own timeline.
	MembershipCursor time.Time `json:"membership_cursor,omitempty"`

	// Shared-project sweep state: when the listing was last refreshed,
	// and a per-project membership-time cursor.
	LastSharedSweep time.Time            `json:"last_shared_sweep,omitempty"`
	SharedCursors   map[string]time.Time `json:"shared_cursors,omitempty"`
	// SharedReconciled records, per space, when a sweep last read its
	// whole membership stream and dropped local strays.
	SharedReconciled map[string]time.Time `json:"shared_reconciled,omitempty"`
	// SharedReconcileTried records when a full pass over a space last
	// started. Later than SharedReconciled means that pass failed, and
	// the sweep waits a reconcile interval before trying again.
	SharedReconcileTried map[string]time.Time `json:"shared_reconcile_tried,omitempty"`
	// LostSpaces records the spaces a sweep dropped because they are no
	// longer shared with this account, newest last. The sweep usually
	// runs in the background, so this is how `shmem admin status` can
	// explain a store that shrank.
	LostSpaces []LostSpace `json:"lost_spaces,omitempty"`

	path string // not serialized
}

// LostSpace is one space a sweep dropped after losing read access to it.
type LostSpace struct {
	Space   string    `json:"space"`
	Removed int       `json:"removed"` // replicas deleted from the local store
	At      time.Time `json:"at"`
}

// maxLostSpaces bounds State.LostSpaces; older entries are dropped first.
const maxLostSpaces = 20

// recordLostSpace appends a lost space, keeping the newest maxLostSpaces.
func (s *State) recordLostSpace(ls LostSpace) {
	s.LostSpaces = append(s.LostSpaces, ls)
	if n := len(s.LostSpaces); n > maxLostSpaces {
		s.LostSpaces = s.LostSpaces[n-maxLostSpaces:]
	}
}

// clearLostSpace forgets a space once it is readable again, so the
// notice only names spaces that are still lost.
func (s *State) clearLostSpace(ref string) {
	kept := s.LostSpaces[:0]
	for _, ls := range s.LostSpaces {
		if ls.Space != ref {
			kept = append(kept, ls)
		}
	}
	s.LostSpaces = kept
}

// LostSpacesSince returns the lost spaces recorded at or after t.
func (s *State) LostSpacesSince(t time.Time) []LostSpace {
	var out []LostSpace
	for _, ls := range s.LostSpaces {
		if !ls.At.Before(t) {
			out = append(out, ls)
		}
	}
	return out
}

// LoadState reads (or creates) state.json at dir. Mismatched
// RemoteURL is treated as a fresh start.
func LoadState(dir, expectedRemoteURL string) (*State, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, fmt.Errorf("sync state: create dir: %w", err)
	}
	path := filepath.Join(dir, "state.json")
	st := &State{path: path, RemoteURL: expectedRemoteURL}

	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return st, nil
		}
		return nil, fmt.Errorf("sync state: read: %w", err)
	}
	var on disk
	if err := json.Unmarshal(data, &on); err != nil {
		// Corrupt — treat as fresh; 30d catch-up window covers.
		return st, nil
	}
	if on.RemoteURL != "" && on.RemoteURL != expectedRemoteURL {
		return st, nil // different server, fresh cursor
	}
	st.LastSync = on.LastSync
	st.PulledAt = on.PulledAt
	st.PullSeq = on.PullSeq
	st.PullEpoch = on.PullEpoch
	st.PullFloor = on.PullFloor
	st.Account = on.Account
	st.MembershipCursor = on.MembershipCursor
	st.LastSharedSweep = on.LastSharedSweep
	st.SharedCursors = on.SharedCursors
	st.SharedReconciled = on.SharedReconciled
	st.SharedReconcileTried = on.SharedReconcileTried
	st.LostSpaces = on.LostSpaces
	st.People = on.People
	return st, nil
}

// disk separates the JSON shape from State's transient path field.
type disk struct {
	LastSync             time.Time            `json:"last_sync"`
	PullSeq              *int64               `json:"pull_seq,omitempty"`
	PullEpoch            string               `json:"pull_epoch,omitempty"`
	PullFloor            time.Time            `json:"pull_floor,omitzero"`
	RemoteURL            string               `json:"remote_url,omitempty"`
	PulledAt             time.Time            `json:"pulled_at,omitempty"`
	Account              string               `json:"account,omitempty"`
	MembershipCursor     time.Time            `json:"membership_cursor,omitempty"`
	LastSharedSweep      time.Time            `json:"last_shared_sweep,omitempty"`
	SharedCursors        map[string]time.Time `json:"shared_cursors,omitempty"`
	SharedReconciled     map[string]time.Time `json:"shared_reconciled,omitempty"`
	SharedReconcileTried map[string]time.Time `json:"shared_reconcile_tried,omitempty"`
	LostSpaces           []LostSpace          `json:"lost_spaces,omitempty"`
	People               map[string]string    `json:"people,omitempty"`
}

// Save persists state to disk. Best-effort — hot path ignores errors.
func (s *State) Save() error {
	if s.path == "" {
		return nil
	}
	data, err := json.MarshalIndent(disk{
		LastSync:             s.LastSync,
		PullSeq:              s.PullSeq,
		PullEpoch:            s.PullEpoch,
		PullFloor:            s.PullFloor,
		RemoteURL:            s.RemoteURL,
		PulledAt:             s.PulledAt,
		Account:              s.Account,
		MembershipCursor:     s.MembershipCursor,
		LastSharedSweep:      s.LastSharedSweep,
		SharedCursors:        s.SharedCursors,
		SharedReconciled:     s.SharedReconciled,
		SharedReconcileTried: s.SharedReconcileTried,
		LostSpaces:           s.LostSpaces,
		People:               s.People,
	}, "", "  ")
	if err != nil {
		return err
	}
	// Temp file + rename: a concurrent reader (another process's
	// LoadState) sees the old file or the new one, never a torn write
	// it would read as corrupt and reset every cursor over.
	tmp, err := os.CreateTemp(filepath.Dir(s.path), ".state-*.json")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0600); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), s.path); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return nil
}
