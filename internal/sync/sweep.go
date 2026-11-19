package sync

import (
	"context"
	"errors"
	"os"
	"time"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/warn"
)

// Shared-project auto-pull. Projects other users shared with you sync
// like your own root does: every pre-read pull also sweeps them
// incrementally, so a teammate's shared facts are simply present when
// you read — no manual pull command. Trust follows project membership:
// being in the group IS the consent to receive its content.
//
// Sweeps cursor on MEMBERSHIP time, not fact time: sharing an old fact
// creates a new membership row, and that row is what the sweep sees.
// Fact bytes are fetched only for ids the local db lacks, and a fact
// keeps its one global id when it lands. Foreign replicas are stored
// project-less; their placement is a local membership row under the
// full ref ("owner/name"), so a foreign space can never collide with a
// local project tag.

const (
	// defaultSweepInterval bounds how often the shared-project listing
	// is re-fetched. Between sweeps, reads cost nothing extra.
	// SHMEM_SWEEP_INTERVAL overrides (e.g. "5s" in demos/tests).
	defaultSweepInterval = 2 * time.Minute
	sweepPageSize        = 500

	// defaultReconcileInterval bounds how often a sweep re-reads a
	// space's whole membership stream to drop local copies the server
	// no longer holds there (see reconcileStrays), against a server
	// that does not report the space's membership count. A server that
	// does lets the sweep reconcile only when strays exist.
	// SHMEM_RECONCILE_INTERVAL overrides.
	defaultReconcileInterval = 6 * time.Hour
)

func sweepInterval() time.Duration {
	if v := os.Getenv("SHMEM_SWEEP_INTERVAL"); v != "" {
		// Positive only: "0"/negative parse fine but would defeat the
		// debounce entirely, re-sweeping every project on every read.
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultSweepInterval
}

func reconcileInterval() time.Duration {
	if v := os.Getenv("SHMEM_RECONCILE_INTERVAL"); v != "" {
		if d, err := time.ParseDuration(v); err == nil && d > 0 {
			return d
		}
	}
	return defaultReconcileInterval
}

// SweepSharedProjects pulls new membership rows (and any missing fact
// bytes) from every project shared with this user, applying unshare
// events as it goes. Debounced via State.LastSharedSweep; a no-remote
// orchestrator is a no-op, and so is one that finds another sync in
// progress. Errors are per-project best-effort — one unreachable share
// must not break reads.
func (s *SyncedMemoryDB) SweepSharedProjects(ctx context.Context) {
	if s.remote == nil {
		return
	}
	release, err := s.acquireSyncLock(ctx, false)
	if err != nil {
		return
	}
	defer release()
	s.sweepSharedProjects(ctx)
}

// SweepSharedProjectsNow is SweepSharedProjects without the debounce,
// waiting for the sync lock: something was just shared (EXPERIMENTAL).
func (s *SyncedMemoryDB) SweepSharedProjectsNow(ctx context.Context) {
	if s.remote == nil {
		return
	}
	release, err := s.acquireSyncLock(ctx, true)
	if err != nil {
		return
	}
	defer release()
	s.mu.Lock()
	s.state.LastSharedSweep = time.Time{}
	s.mu.Unlock()
	s.sweepSharedProjects(ctx)
}

// sweepSharedProjects is SweepSharedProjects for a caller already
// holding the sync lock.
func (s *SyncedMemoryDB) sweepSharedProjects(ctx context.Context) {
	if s.remote == nil {
		return
	}
	s.mu.Lock()
	last := s.state.LastSharedSweep
	s.mu.Unlock()
	// SHMEM_READ_SWEEP=always (EXPERIMENTAL): every pull, a read's
	// pre-read pull included, sweeps shared projects.
	if !last.IsZero() && time.Since(last) < sweepInterval() && os.Getenv("SHMEM_READ_SWEEP") != "always" {
		return
	}

	projects, complete, err := s.remote.ListSharedProjectsComplete(ctx)
	if err != nil {
		return
	}
	if complete {
		s.dropLostSpaces(projects)
	}
	s.mu.Lock()
	for _, ref := range projects {
		s.state.clearLostSpace(ref)
	}
	s.mu.Unlock()
	for _, ref := range projects {
		s.sweepSpace(ctx, ref)
	}
	// Names are display only: a server without the people tool, or one
	// that fails to answer, leaves the cached names as they were.
	people, peopleErr := s.remote.People(ctx)

	s.mu.Lock()
	if peopleErr == nil {
		s.state.People = people
	}
	s.state.LastSharedSweep = time.Now()
	_ = s.state.Save()
	s.mu.Unlock()
}

// sweepSpace pulls one space incrementally, then decides whether a
// full re-read is needed to drop strays. The first pass is always full
// (it clears strays left before servers retracted on delete). After
// that, a server reporting the space's membership count settles it:
// once the stream is mirrored, holding more memberships locally than
// the space has means some left without an event. Against an older
// server, the full pass runs every reconcileInterval instead. A full
// pass that failed is not retried until a reconcile interval has
// passed, so a flaky remote costs one full re-read per interval rather
// than one per sweep.
func (s *SyncedMemoryDB) sweepSpace(ctx context.Context, ref string) {
	s.mu.Lock()
	reconciled := s.state.SharedReconciled[ref]
	tried := s.state.SharedReconcileTried[ref]
	s.mu.Unlock()
	backoff := tried.After(reconciled) && time.Since(tried) < reconcileInterval()
	if reconciled.IsZero() && !backoff {
		_, _ = s.pullSharedProject(ctx, ref, true)
		return
	}
	stats, err := s.pullSharedProject(ctx, ref, false)
	if err != nil || backoff {
		return
	}
	full := false
	if stats.ServerTotal >= 0 {
		local, lerr := s.local.Store.MembershipCount(ref)
		full = lerr == nil && local > stats.ServerTotal
	} else {
		full = time.Since(reconciled) >= reconcileInterval()
	}
	if full {
		_, _ = s.pullSharedProject(ctx, ref, true)
	}
}

// dropLostSpaces removes local copies of spaces the user can no longer
// read: a foreign space held locally but absent from the server's
// current listing was deleted, or the user's grant or group membership
// was revoked. Keeping its content would outlive the access that let
// it in. Every membership under the space goes, and replicas left with
// no membership are deleted (the refcount rule — the user's own facts
// are never deleted, they just leave the space). The space's cursor is
// forgotten, so regaining access re-pulls it from the start.
//
// Only a successful, complete listing reaches here: an unreachable
// server, or one that could not read some projects, must not read as
// "access revoked". A listing that wrongly omits a space anyway costs a
// re-pull once it reappears, never data the user owns.
func (s *SyncedMemoryDB) dropLostSpaces(listed []string) {
	held, err := s.local.Store.ForeignSpaces()
	if err != nil {
		return
	}
	readable := make(map[string]bool, len(listed))
	for _, ref := range listed {
		readable[ref] = true
	}
	dropped := false
	for _, ref := range held {
		if readable[ref] {
			continue
		}
		ids, err := s.local.Store.FactIDsInProjects([]string{ref})
		if err != nil {
			continue
		}
		removed := 0
		for id := range ids {
			if ok, _ := s.local.Store.RemoveMembership(id, ref); ok {
				if gone, _ := s.local.Store.DeleteIfOrphanReplica(id); gone {
					removed++
				}
			}
		}
		warn.Warnf("sync", "%s is no longer shared with you; removed %d of its %s from this store",
			ref, removed, pluralFacts(removed))
		s.mu.Lock()
		delete(s.state.SharedCursors, ref)
		delete(s.state.SharedReconciled, ref)
		delete(s.state.SharedReconcileTried, ref)
		s.state.recordLostSpace(LostSpace{Space: ref, Removed: removed, At: time.Now()})
		s.mu.Unlock()
		dropped = true
	}
	if dropped {
		s.local.Save()
		s.mu.Lock()
		_ = s.state.Save()
		s.mu.Unlock()
	}
}

func pluralFacts(n int) string {
	if n == 1 {
		return "fact"
	}
	return "facts"
}

// SharedPullStats summarizes one pass over a shared project's
// membership stream.
type SharedPullStats struct {
	Memberships int // membership rows seen
	Inserted    int // fact bytes newly stored locally
	Retracted   int // memberships removed by unshare events
	Strays      int // memberships removed because the server no longer holds them
	// ServerTotal is the space's membership count as the server
	// reported it on the last page, or -1 when it did not.
	ServerTotal int
}

// ErrNoRemote reports a shared-project pull with no reachable remote.
var ErrNoRemote = errors.New("no reachable remote")

// PullSharedProject is the sweep of one foreign space, on demand and
// from the start of its membership stream rather than its cursor:
// every membership is (re)mirrored under the full ref, missing bytes
// land as replicas, unshare events apply, and local copies the space
// no longer holds are dropped (reconcileStrays). This is what `shmem pull
// --project OWNER/NAME` runs, so an explicit pull of a shared project
// stores exactly what the background sweep would — never a bare-NAME
// membership that would collide with a local project and pin the
// replica against its owner's retractions.
func (s *SyncedMemoryDB) PullSharedProject(ctx context.Context, ref string) (SharedPullStats, error) {
	if s.remote == nil {
		return SharedPullStats{}, ErrNoRemote
	}
	release, err := s.acquireSyncLock(ctx, true)
	if err != nil {
		return SharedPullStats{}, err
	}
	defer release()
	return s.pullSharedProject(ctx, ref, true)
}

// pullSharedProject pages one shared project's membership stream from
// its per-project cursor (or from the start, when fromStart): mirror
// the membership (under the full ref), fetch fact bytes the local db
// lacks, apply unshare events. A pass over the whole stream also
// reconciles: it has seen every membership the space holds, so it
// drops the local ones the server no longer has.
func (s *SyncedMemoryDB) pullSharedProject(ctx context.Context, ref string, fromStart bool) (SharedPullStats, error) {
	stats := SharedPullStats{ServerTotal: -1}
	started := time.Now()
	s.mu.Lock()
	if s.state.SharedCursors == nil {
		s.state.SharedCursors = map[string]time.Time{}
	}
	cursor := s.state.SharedCursors[ref]
	s.mu.Unlock()
	var seen map[types.FactID]bool
	if fromStart || cursor.IsZero() {
		cursor = time.Unix(0, 0) // the whole project
		seen = map[types.FactID]bool{}
		s.mu.Lock()
		if s.state.SharedReconcileTried == nil {
			s.state.SharedReconcileTried = map[string]time.Time{}
		}
		s.state.SharedReconcileTried[ref] = started
		_ = s.state.Save()
		s.mu.Unlock()
	}

	for {
		page, err := s.remote.ListMembershipsPage(ctx, cursor, sweepPageSize, ref)
		if err != nil {
			return stats, err // best-effort for the sweep; next read retries
		}
		rows, hasMore := page.Memberships, page.HasMore
		stats.ServerTotal = page.ProjectTotal
		stats.Memberships += len(rows)

		// Cursor advances for every row seen — advancing only on
		// insert re-fetches fully-mirrored pages forever.
		var missing []types.FactID
		for _, m := range rows {
			if m.TS.After(cursor) {
				cursor = m.TS
			}
			if seen != nil {
				seen[m.FactID] = true
			}
			if existing, gerr := s.local.Store.Get(m.FactID); gerr != nil || existing == nil {
				missing = append(missing, m.FactID)
			}
		}

		var pulled []types.Fact
		if len(missing) > 0 {
			pulled, err = s.remote.GetFacts(ctx, missing, ref)
			if err != nil {
				return stats, err
			}
			for _, f := range pulled {
				// Foreign replicas land project-less; placement is the
				// local membership row under the full ref, below. The
				// replica marker makes the bytes refcount-deletable on
				// last membership loss — stamped here, never trusted
				// from the wire.
				f.Project = ""
				if f.Metadata == nil {
					f.Metadata = map[string]string{}
				}
				f.Metadata[store.ViaKey] = store.ViaSweep
				if _, ierr := s.local.InsertFact(f); ierr != nil {
					continue
				}
				stats.Inserted++
			}
		}
		for _, m := range rows {
			_, _ = s.local.Store.AddMembership(m.FactID, ref, m.Actor, m.TS)
		}
		stats.Retracted += ApplyShareEvents(s.local, ref, pulled)

		// Persist per-page so an interrupted sweep resumes forward.
		s.mu.Lock()
		s.state.SharedCursors[ref] = cursor
		_ = s.state.Save()
		s.mu.Unlock()

		if !hasMore || len(rows) == 0 {
			break
		}
	}
	if seen != nil {
		stats.Strays = s.reconcileStrays(ref, seen, started)
		s.mu.Lock()
		if s.state.SharedReconciled == nil {
			s.state.SharedReconciled = map[string]time.Time{}
		}
		s.state.SharedReconciled[ref] = started
		_ = s.state.Save()
		s.mu.Unlock()
	}
	return stats, nil
}

// reconcileStrays drops local memberships under a foreign space that
// the server's complete membership stream (seen) no longer lists, and
// deletes replicas left with none (the refcount rule; the user's own
// facts only leave the space). This is the backstop for a fact that
// left the space without an unshare event ever reaching this client —
// deleted by a server that did not yet publish retractions on delete.
// A membership recorded locally after the stream was read (started)
// is kept: it may be a share this client made meanwhile.
func (s *SyncedMemoryDB) reconcileStrays(ref string, seen map[types.FactID]bool, started time.Time) int {
	local, err := s.local.Store.MembershipsSince(time.Unix(0, 0), 0, ref)
	if err != nil {
		return 0
	}
	dropped := 0
	for _, m := range local {
		if seen[m.FactID] || !m.TS.Before(started) {
			continue
		}
		if ok, _ := s.local.Store.RemoveMembership(m.FactID, ref); ok {
			dropped++
			_, _ = s.local.Store.DeleteIfOrphanReplica(m.FactID)
		}
	}
	if dropped > 0 {
		s.local.Save()
	}
	return dropped
}
