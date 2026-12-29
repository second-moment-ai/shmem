// Package sharing implements the share / unshare flows — the one gate
// through which content becomes visible beyond a private store. The
// CLI, the MCP agent tools, and the dashboard all compose these
// functions so every surface has identical semantics: redaction at the
// boundary, a membership placing the fact in the target project, a
// space-log event the audience can see, and a private ledger entry.
//
// The shared unit is the FACT, and sharing MOVES MEMBERSHIPS, not
// bytes: a project is a set of facts, a share adds a membership row, an
// unshare removes it. A fact keeps one id across every database it
// reaches — there are no copies and no origin pointers. The fact's
// bytes replicate to a root exactly when some membership there requires
// them, and leave when the last one does (foreign facts only; your own
// facts are never deleted by membership changes).
//
// Targets are projects. A bare name ("team-memories") is a project in
// your own root; an owner-qualified ref ("dan/team-wiki") is a project
// in another user's root that you hold a write grant on — a co-writable
// space. Who can READ a target is the project's grants
// (`shmem project share`), managed separately from the act of sharing.
//
// Space-log events ride the data plane: each share / unshare also
// shares a `kind=share-event` fact into the target, so the
// audience-visible history replicates with the memberships — and an
// unshare event doubles as the tombstone that tells pulling clients to
// drop their local membership (see sync.ApplyShareEvents). Events carry
// ids, counts, and actors ONLY — never content snippets: the log
// renders snippets by joining to the live fact, so retracting a fact
// leaves no residue in the event stream. Snippets live in the private
// ledger, which never leaves the author's machine.
//
// Content is transformed only by minting facts; the boundary only
// places or refuses. A redact/substitute share-filter hit mints the
// cleaned content as a NEW private fact and shares that — every shared
// fact is byte-identical to a fact in the author's store. Only
// drop-class rules block, loudly.
//
// Trusted-group model: anyone with write access to a project may share
// into it and retract ANY fact from it, not just their own. Every such
// act is stamped with the actor's identity in the membership row and
// the event log — attribution is the accountability mechanism.
package sharing

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/caller"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/remotes"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/storeloc"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/types"
)

// DefaultSpace is the project facts share into when none is named.
const DefaultSpace = "team-memories"

// Publisher carries the identity and paths a sharing flow runs under.
type Publisher struct {
	Root       string // shmem root
	DBPath     string // unified DB path
	ActorUser  string
	ActorAgent string
	// Host is set when the Publisher runs inside the server, on an
	// account's root; see Host. Nil on clients.
	Host Host
	// Account is the canonical account identity stamped as the owner of
	// facts the flow writes. Empty means the account cached by sync.
	Account string
	// CollapseTools ships each tool fact as its call alone, its output
	// left out (see CollapseTool), through the same stand-in a share
	// filter's redaction uses. Set for a nominated span whose rule
	// doesn't keep tool output; a fact shared by id ships as written.
	CollapseTools bool
	// ScrubPaths ships home directories as ~ and agent scratch and temp
	// directories as <tmp> (see ScrubPaths), and leaves out links to
	// the author's agent sessions and artifacts (see ScrubLinks),
	// through the same stand-in. Set for every nominated span, whatever
	// its form; a fact shared by id ships as written.
	ScrubPaths bool
	// TidyHandbacks ships a subagent's hand-back as its label and the
	// report, without the harness's wrapping (see TidyHandback). It is
	// implied by CollapseTools and ScrubPaths, so every nominated span
	// has it; set it for a span read with neither.
	TidyHandbacks bool
}

// Loc is where the Publisher's account keeps its stores.
func (p Publisher) Loc() storeloc.Location {
	return storeloc.Location{Root: p.Root, DBPath: p.DBPath}
}

// Host is the server a Publisher runs inside. A client Publisher has
// none: it writes its own store and reaches the server over the default
// remote. A server-side Publisher works on one account's root, which IS
// the server copy, so it has no remote: every write goes through its
// Host, under the server's write lock and permission checks.
type Host interface {
	// InsertFact writes a new fact into the account's root.
	InsertFact(f types.Fact) error
	// AddMembership places a fact in a project: one of the account's own
	// by bare name, or another account's by owner/name, checked against
	// the account's write grant. fact carries the bytes when the target
	// root may not hold them.
	AddMembership(factID types.FactID, project string, fact *types.Fact) error
	// RemoveMembership takes a fact out of a project, named as above.
	RemoveMembership(factID types.FactID, project string) error
	// SharedProjects lists the owner/name projects the account can
	// reach; ok=false when that can't be determined.
	SharedProjects() (refs []string, ok bool)
	// HasMembership reports whether a fact is in another account's
	// project (owner/name) the account can read. The account's root
	// keeps no copy of those memberships, so this is how the server
	// finds where the account placed its facts in other spaces.
	HasMembership(factID types.FactID, project string) (bool, error)
}

// NewPublisher builds a Publisher from the ambient environment. The actor
// agent is the CLI's resolved label; MCP callers replace it with the label
// of the client making the request.
func NewPublisher() Publisher {
	return Publisher{
		Root:       projects.GetShmemRoot(),
		DBPath:     projects.GetActiveDBPath(),
		ActorUser:  os.Getenv("SHMEM_CALLER_USER"),
		ActorAgent: caller.Agent(),
	}
}

// Result reports what a share/unshare did.
type Result struct {
	FactIDs []string // fact ids the act covered
	Snippet string   // first line of the first fact, for display
	Target  string   // project ref the action applied to
	// LedgerEntries has one row per fact (per-fact rows keep unshare
	// of a single span member exact).
	LedgerEntries []shares.Entry
	// RedactionNotes lists per-fact "redacted: <old-id> → <new-id>"
	// substitutions the share filters performed ("tool output left
	// out: …" for a tool call that was only collapsed).
	RedactionNotes []string
	// GrantWarning is set when the target is an own project with no
	// group grants — the share succeeded but nobody can read it yet.
	GrantWarning string
	// RemainsIn lists other grant-bearing projects a just-unshared
	// fact still belongs to — the retraction warning that the content
	// is still visible elsewhere.
	RemainsIn []string
}

// Share places a span of facts into one target project: redaction pass
// (redact/substitute mint cleaned private facts and place those; drop
// blocks), membership conflict check, project ensure (own targets),
// membership rows + a space-log event, ledger entries.
//
// Foreign targets (owner/name) write directly to the owner's root over
// the remote — gated server-side by a write grant, arbitrated under the
// server's write lock — and fail loudly when the remote is unreachable:
// a share is a speech act, not a queued eventuality.
func (p Publisher) Share(factIDs []string, target string) (Result, error) {
	if target == "" {
		return Result{}, fmt.Errorf("a target project is required")
	}
	if len(factIDs) == 0 {
		return Result{}, fmt.Errorf("nothing to share: no fact ids given")
	}
	// The caller's own account as owner is their own project (see
	// OwnTarget): placed, checked for conflicts and recorded under the
	// bare name, like any share to it.
	target = p.OwnTarget(target)
	// Refused before anything is minted or created: a rule, the default
	// target setting or a retarget can aim here as well as share_facts.
	if err := projects.ShareTargetError(target); err != nil {
		return Result{}, err
	}
	_, projectName, isForeign := permissions.ParseProjectRef(target)

	srcFacts, err := p.getFacts(factIDs)
	if err != nil {
		return Result{}, err
	}
	if err := RefuseReads(srcFacts); err != nil {
		return Result{}, err
	}

	// Redaction at the trust boundary: transformations mint new private
	// facts; the boundary itself only places or refuses. Phase 1 only
	// evaluates the filters — drop rules block BEFORE anything is
	// minted, so an aborted share leaves no residue.
	filtered, err := p.evalShareFilters(srcFacts, projectName)
	if err != nil {
		return Result{}, err
	}

	// Conflict checks run on the SOURCE ids: an unredacted re-share is
	// caught by the membership check (own targets); a redacted source
	// mints a fresh id every time, so its dedup anchor is the ledger —
	// an active publish entry recording this source into this target.
	if !isForeign {
		if err := p.checkOwnConflict(projectName, "share", factIDs); err != nil {
			return Result{}, err
		}
	}
	if err := p.checkRedactedConflict(srcFacts, target); err != nil {
		return Result{}, err
	}

	// Phase 2: mint the cleaned facts.
	outgoing, redactedFrom, redactionNotes, err := p.mintFiltered(srcFacts, filtered)
	if err != nil {
		return Result{}, err
	}

	ids := make([]string, len(outgoing))
	for i, f := range outgoing {
		ids[i] = string(f.ID)
	}
	snippet := ShareTitle(outgoing)
	eventFact := p.buildEventFact("share", ids)

	grantWarning := ""
	if isForeign {
		if err := p.shareRemote(target, outgoing, eventFact); err != nil {
			return Result{}, fmt.Errorf("share to %s: %w", target, err)
		}
		// Mirror the placement locally under the full ref so scoping
		// and `share show` see it immediately (the sweep would add it
		// on the next pull anyway; AddMembership is idempotent). The
		// server keeps no such mirror: an account's root holds only its
		// own projects' memberships, and the server records the event
		// in it itself.
		if p.Host == nil {
			p.withLocalDB(func(memDB *db.MemoryDB) {
				for _, id := range ids {
					_, _ = memDB.Store.AddMembership(types.FactID(id), target, p.ActorUser, time.Time{})
				}
				p.recordForeignEvent(memDB, target, eventFact)
			})
		}
	} else {
		if err := p.ensureOwnProject(projectName); err != nil {
			return Result{}, err
		}
		if err := p.shareOwn(projectName, ids, eventFact); err != nil {
			return Result{}, err
		}
		grantWarning = p.grantWarningFor(projectName)
	}

	var entries []shares.Entry
	for i, id := range ids {
		refs := map[string]string{"snippet": factSnippet(outgoing[i]), "span_head": ids[0], "event": string(eventFact.ID)}
		src := redactedFrom[id]
		if from := standInSource(srcFacts[i]); from != "" {
			// A nomination's redacted stand-in: the dedup anchor is the
			// fact it stands in for, not the stand-in.
			src = from
		}
		if src != "" {
			// The dedup anchor for redacted shares: which SOURCE this
			// minted fact stands in for (private, ledger-only).
			refs["redacted_source"] = src
		}
		entry, err := shares.AppendAt(p.Loc(), shares.Entry{
			ActorUser:  p.ActorUser,
			ActorAgent: p.ActorAgent,
			Action:     shares.ActionPublish,
			Unit:       shares.UnitFact,
			Selector:   id,
			Target:     target,
			SourceIDs:  ids,
			Refs:       refs,
			Note:       strings.Join(redactionNotes, "; "),
		})
		if err != nil {
			return Result{}, fmt.Errorf("shared but ledger write failed: %w", err)
		}
		entries = append(entries, entry)
	}

	return Result{
		FactIDs: ids, Snippet: snippet, Target: target,
		LedgerEntries: entries, RedactionNotes: redactionNotes,
		GrantWarning: grantWarning,
	}, nil
}

// Unshare retracts facts from one target: removes the memberships
// (loudly conflicting when already gone), shares an unshare event (the
// tombstone) into the target so pulling clients drop their local
// memberships, refcounts foreign orphans, and records each retraction
// in the private ledger. Any writer may retract any fact in the space
// (trusted-group model) — the act is attributed.
func (p Publisher) Unshare(factIDs []string, target string) (Result, error) {
	if target == "" {
		return Result{}, fmt.Errorf("a target project is required")
	}
	if len(factIDs) == 0 {
		return Result{}, fmt.Errorf("nothing to unshare: no fact ids given")
	}
	target = p.OwnTarget(target)
	_, projectName, isForeign := permissions.ParseProjectRef(target)

	// Snippets for the private ledger, captured before any deletion.
	// Facts already gone from this store (a foreign author's fact we
	// never pulled) just have no snippet.
	snippets := map[string]string{}
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range factIDs {
			if f, err := memDB.Store.Get(types.FactID(id)); err == nil && f != nil {
				snippets[id] = factSnippet(*f)
			}
		}
	})

	eventFact := p.buildEventFact("unshare", factIDs)

	if isForeign {
		if err := p.unshareRemote(target, factIDs, eventFact); err != nil {
			return Result{}, fmt.Errorf("unshare from %s: %w", target, err)
		}
		p.withLocalDB(func(memDB *db.MemoryDB) {
			if p.Host != nil {
				return // no local mirror on the server; see Share
			}
			for _, id := range factIDs {
				if ok, _ := memDB.Store.RemoveMembership(types.FactID(id), target); ok {
					_, _ = memDB.Store.DeleteIfOrphanReplica(types.FactID(id))
				}
			}
			p.recordForeignEvent(memDB, target, eventFact)
			memDB.Save()
		})
	} else {
		if err := p.checkOwnConflict(projectName, "unshare", factIDs); err != nil {
			return Result{}, err
		}
		if err := p.unshareOwn(projectName, factIDs, eventFact); err != nil {
			return Result{}, err
		}
	}

	remains := p.remainingGrantedSpaces(factIDs, target)

	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return Result{}, err
	}
	defer ledger.Close()
	var entries []shares.Entry
	for _, id := range factIDs {
		refs := map[string]string{"event": string(eventFact.ID)}
		if sn := snippets[id]; sn != "" {
			refs["snippet"] = sn
		}
		entry, err := ledger.Append(shares.Entry{
			ActorUser:  p.ActorUser,
			ActorAgent: p.ActorAgent,
			Action:     shares.ActionRevoke,
			Unit:       shares.UnitFact,
			Selector:   id,
			Target:     target,
			Refs:       refs,
		})
		if err != nil {
			return Result{}, err
		}
		entries = append(entries, entry)
	}

	snippet := ""
	if len(factIDs) > 0 {
		snippet = snippets[factIDs[0]]
	}
	return Result{
		FactIDs: factIDs, Snippet: snippet, Target: target,
		LedgerEntries: entries, RemainsIn: remains,
	}, nil
}

// SharesOf answers "where is this fact currently shared?" directly
// from the memberships relation — live state, not ledger replay. Only
// grant-bearing own projects and foreign refs count as shared; a
// membership in an unshared own project is just organization.
func (p Publisher) SharesOf(factID string) ([]store.Membership, error) {
	shared, err := p.sharesOfAll([]string{factID})
	return shared[factID], err
}

// sharesOfAll is SharesOf for many facts over one database connection,
// checking each distinct project's grants once — bulk callers (delete,
// unshare of a large span) would otherwise pay a DB open per fact.
func (p Publisher) sharesOfAll(factIDs []string) (map[string][]store.Membership, error) {
	out := make(map[string][]store.Membership, len(factIDs))
	shared := map[string]bool{}
	var oerr error
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range factIDs {
			ms, err := memDB.Store.MembershipsOf(types.FactID(id))
			if err != nil {
				oerr = err
				return
			}
			for _, m := range ms {
				isShared, seen := shared[m.Project]
				if !seen {
					isShared = p.isSharedSpace(m.Project)
					shared[m.Project] = isShared
				}
				if isShared {
					out[id] = append(out[id], m)
				}
			}
		}
	})
	if oerr == nil && p.Host != nil {
		oerr = p.foreignPlacements(factIDs, out)
	}
	return out, oerr
}

// foreignPlacements adds, on the server, the account's placements of
// facts in other accounts' projects: the ledger's standing shares into
// owner/name targets, each confirmed against the owner's root.
func (p Publisher) foreignPlacements(factIDs []string, out map[string][]store.Membership) error {
	want := make(map[string]bool, len(factIDs))
	for _, id := range factIDs {
		want[id] = true
	}
	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return err
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		return err
	}
	for _, e := range active {
		if e.Unit != shares.UnitFact || !want[e.Selector] {
			continue
		}
		if _, _, foreign := permissions.ParseProjectRef(e.Target); !foreign {
			continue
		}
		if ok, err := p.Host.HasMembership(types.FactID(e.Selector), e.Target); err != nil || !ok {
			continue // retracted since, or the grant is gone
		}
		out[e.Selector] = append(out[e.Selector], store.Membership{
			FactID: types.FactID(e.Selector), Project: e.Target, Actor: e.ActorUser, TS: e.Timestamp,
		})
	}
	return nil
}

// isSharedSpace reports whether a project name is an audience-bearing
// space: a foreign ref (owner/name), or an own project with at least
// one group grant.
func (p Publisher) isSharedSpace(name string) bool {
	name = p.OwnTarget(name)
	if _, _, isForeign := permissions.ParseProjectRef(name); isForeign {
		return true
	}
	projectPath, err := p.projectPath(name)
	if err != nil {
		return false
	}
	pp, err := permissions.LoadProjectPermissions(projectPath)
	return err == nil && pp != nil && len(pp.Grants) > 0
}

// projectPath is an own project's config directory under the
// Publisher's root (which holds its grants and share filters).
func (p Publisher) projectPath(name string) (string, error) {
	if p.Root == "" {
		return projects.GetProjectPath(name)
	}
	if err := projects.ValidateProjectName(name); err != nil {
		return "", err
	}
	return filepath.Join(p.Root, "projects", name), nil
}

// remote is the default remote a client Publisher mirrors to and reaches
// other accounts through. A server-side Publisher has none.
func (p Publisher) remote() (remotes.Remote, bool) {
	if p.Host != nil {
		return remotes.Remote{}, false
	}
	return defaultRemote()
}

// remainingGrantedSpaces lists the audience-bearing spaces the facts
// still belong to after an unshare from `except` — the "still visible
// elsewhere" warning.
func (p Publisher) remainingGrantedSpaces(factIDs []string, except string) []string {
	byFact, err := p.sharesOfAll(factIDs)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, id := range factIDs {
		for _, m := range byFact[id] {
			if m.Project == except || seen[m.Project] {
				continue
			}
			seen[m.Project] = true
			out = append(out, m.Project)
		}
	}
	return out
}

// checkOwnConflict enforces loud, reject-the-second-writer semantics
// against the local memberships relation — authoritative for own
// targets (racing foreign writers are arbitrated server-side).
func (p Publisher) checkOwnConflict(projectName, event string, ids []string) error {
	var cerr error
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range ids {
			ms, err := memDB.Store.MembershipsOf(types.FactID(id))
			if err != nil {
				cerr = err
				return
			}
			member := false
			for _, m := range ms {
				if m.Project == projectName {
					member = true
					break
				}
			}
			switch event {
			case "share":
				if member {
					cerr = fmt.Errorf("%s is already shared to %s (unshare it first to retract-and-replace)", id, projectName)
					return
				}
			case "unshare":
				if !member {
					cerr = fmt.Errorf("%s is not in %s (already retracted?)", id, projectName)
					return
				}
			}
		}
	})
	return cerr
}

// isAlreadyShared / isAlreadyGone recognize the remote's idempotent
// end-state conflicts (mirroring the mcpserver add_membership /
// remove_membership conflict text). The per-id remote loops below are
// not transactional: a mid-loop failure leaves earlier ids already
// placed (or removed) on the remote while the local write never runs, so
// a naive retry would hit a permanent "already shared" / "already gone"
// wall on exactly those ids and could never finish. Tolerating the
// idempotent end-state lets the retry resume to completion. This does
// not mask a same-root race — that's still caught loudly by the local
// AddMembership/RemoveMembership !ok checks, which run against state the
// retry has not yet touched.
func isAlreadyShared(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is already in project")
}

func isAlreadyGone(err error) bool {
	return err != nil && strings.Contains(err.Error(), "is not in project")
}

// shareOwn applies a share to an own target: local membership rows +
// the event fact, mirrored to the hosted root when a remote is
// configured. The mirror is loud — in hosted mode a share without the
// server is a share without its audience.
func (p Publisher) shareOwn(projectName string, ids []string, eventFact types.Fact) error {
	if p.Host != nil {
		for _, id := range ids {
			if err := p.Host.AddMembership(types.FactID(id), projectName, nil); err != nil {
				return err
			}
		}
		ev := p.stampEventOwner(eventFact)
		return p.Host.AddMembership(ev.ID, projectName, &ev)
	}
	// Server first when hosted: it holds the write lock that arbitrates
	// your own machines racing each other. A project local-only on this
	// machine has nothing on the account to mirror to: placing memory in
	// it keeps the memory here.
	if r, ok := p.remote(); ok && !scope.StaysLocal(projectName) {
		conn, ctx, cancel, err := dialRemote(r, p.ActorUser)
		if err != nil {
			return err
		}
		defer cancel()
		defer conn.Close()
		facts, gerr := p.getFacts(ids)
		if gerr != nil {
			return gerr
		}
		for i, id := range ids {
			f := facts[i]
			// Tolerate an id this loop already placed on a prior attempt
			// so a retry after a mid-loop failure can finish.
			if err := conn.AddMembership(ctx, types.FactID(id), projectName, &f); err != nil && !isAlreadyShared(err) {
				return err
			}
		}
		ev := eventFact
		if err := conn.AddMembership(ctx, eventFact.ID, projectName, &ev); err != nil {
			return err
		}
	}
	var serr error
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range ids {
			added, err := memDB.Store.AddMembership(types.FactID(id), projectName, p.ActorUser, time.Time{})
			if err != nil {
				serr = err
				return
			}
			if !added {
				// A concurrent share won the race between the conflict
				// check and this write. Loud, per doctrine — a silent
				// no-op would still ledger and announce a share that
				// changed nothing.
				serr = fmt.Errorf("%s is already shared to %s (a concurrent share got there first)", id, projectName)
				return
			}
		}
		ev := p.stampEventOwner(eventFact)
		ev.Project = projectName
		if _, err := memDB.InsertFact(ev); err != nil {
			serr = fmt.Errorf("share event: %w", err)
			return
		}
		serr = memDB.Save()
	})
	return serr
}

// unshareOwn applies an unshare to an own target, mirroring to the
// hosted root first when configured (same loud contract as shareOwn).
func (p Publisher) unshareOwn(projectName string, ids []string, eventFact types.Fact) error {
	if p.Host != nil {
		for _, id := range ids {
			if err := p.Host.RemoveMembership(types.FactID(id), projectName); err != nil {
				return err
			}
		}
		ev := p.stampEventOwner(eventFact)
		return p.Host.AddMembership(ev.ID, projectName, &ev)
	}
	if r, ok := p.remote(); ok && !scope.StaysLocal(projectName) {
		conn, ctx, cancel, err := dialRemote(r, p.ActorUser)
		if err != nil {
			return err
		}
		defer cancel()
		defer conn.Close()
		for _, id := range ids {
			// Tolerate an id this loop already removed on a prior attempt
			// so a retry after a mid-loop failure can finish.
			if err := conn.RemoveMembership(ctx, types.FactID(id), projectName); err != nil && !isAlreadyGone(err) {
				return err
			}
		}
		ev := eventFact
		if err := conn.AddMembership(ctx, eventFact.ID, projectName, &ev); err != nil {
			return err
		}
	}
	var serr error
	p.withLocalDB(func(memDB *db.MemoryDB) {
		for _, id := range ids {
			ok, err := memDB.Store.RemoveMembership(types.FactID(id), projectName)
			if err != nil {
				serr = err
				return
			}
			if !ok {
				serr = fmt.Errorf("%s is not in %s (a concurrent retraction got there first?)", id, projectName)
				return
			}
			_, _ = memDB.Store.DeleteIfOrphanReplica(types.FactID(id))
		}
		ev := p.stampEventOwner(eventFact)
		ev.Project = projectName
		if _, err := memDB.InsertFact(ev); err != nil {
			serr = fmt.Errorf("unshare event: %w", err)
			return
		}
		serr = memDB.Save()
	})
	return serr
}

// shareRemote places facts into a foreign target over the default
// remote — the co-writable-space path. Deliberately NOT routed through
// the sync queue: a share is a speech act, so an unreachable remote is
// a loud immediate failure, never a silent later delivery. The server
// enforces the write grant and arbitrates conflicts under its lock.
func (p Publisher) shareRemote(target string, outgoing []types.Fact, eventFact types.Fact) error {
	if p.Host != nil {
		for i := range outgoing {
			f := outgoing[i]
			f.Metadata = wireFactMetadata(f.Metadata)
			if err := p.Host.AddMembership(f.ID, target, &f); err != nil && !isAlreadyShared(err) {
				return err
			}
		}
		ev := eventFact
		return p.Host.AddMembership(ev.ID, target, &ev)
	}
	r, ok := defaultRemote()
	if !ok {
		return fmt.Errorf("target %q lives in another user's root, which needs this machine signed in to a shmem server (shmem login)", target)
	}
	conn, ctx, cancel, err := dialRemote(r, p.ActorUser)
	if err != nil {
		return err
	}
	defer cancel()
	defer conn.Close()

	for i := range outgoing {
		f := outgoing[i]
		// Provenance stays author-side: distilled_from names private
		// facts and never travels — only the count does.
		f.Metadata = wireFactMetadata(f.Metadata)
		// Tolerate an id this loop already placed on a prior attempt so a
		// retry after a mid-loop failure can finish.
		if err := conn.AddMembership(ctx, f.ID, target, &f); err != nil && !isAlreadyShared(err) {
			return enrichUnknownTarget(ctx, conn, target, err)
		}
	}
	ev := eventFact
	if err := conn.AddMembership(ctx, eventFact.ID, target, &ev); err != nil {
		return enrichUnknownTarget(ctx, conn, target, err)
	}
	return nil
}

// recordForeignEvent records a share or unshare into another account's
// project in the local store, so this machine's share log shows it at
// once. The event lives in that account's root; the server also records
// it in the sharer's own root, and both copies reach this store later
// (the sweep and the own-root pull) under the same id, so they dedup
// against this one. It is placed under the full ref, as a sweep places
// replicas, and is not queued: the server already holds it.
// Best-effort, like the placement mirror beside it.
func (p Publisher) recordForeignEvent(memDB *db.MemoryDB, target string, eventFact types.Fact) {
	if existing, err := memDB.Store.Get(eventFact.ID); err != nil {
		return
	} else if existing == nil {
		ev := p.stampEventOwner(eventFact)
		ev.Project = ""
		if _, err := memDB.InsertFact(ev); err != nil {
			return
		}
	}
	_, _ = memDB.Store.AddMembership(eventFact.ID, target, p.ActorUser, time.Time{})
	memDB.Save()
}

// enrichUnknownTarget decorates a remote share rejection with the
// resolvable spelling when the failure looks like a target the server
// doesn't know: the raw rejection names only the unknown identity
// ("unknown user \"dan\""), and the reachable form is undiscoverable
// from the error alone. Anything that isn't an identity/permission
// rejection — or a target the listing confirms — passes through
// untouched.
func enrichUnknownTarget(ctx context.Context, conn *remotedb.RemoteMemoryDB, target string, err error) error {
	if !isTargetIdentityErr(err) {
		return err
	}
	refs, lerr := conn.ListSharedProjects(ctx)
	if lerr != nil {
		return err
	}
	for _, ref := range refs {
		if ref == target {
			return err // the target exists; the rejection is something else
		}
	}
	owner, name, _ := permissions.ParseProjectRef(target)
	chk := TargetCheck{Suggestion: suggestRef(refs, owner, name), Reachable: refs}
	return fmt.Errorf("%w\n  target %q is unknown on the remote — %s", err, target, chk.Hint())
}

func isTargetIdentityErr(err error) bool {
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unknown user") ||
		strings.Contains(msg, "permission denied") ||
		strings.Contains(msg, "not found")
}

// wireMetadata renders the metadata that may accompany a fact into
// ANOTHER user's root: an allowlist (store.WireMetadata), so capture
// bookkeeping, provenance (distilled_from), the share filters' marker
// (redacted_by) and local markers all stay with the author.
func wireMetadata(meta map[string]string) map[string]string {
	return store.WireMetadata(meta)
}

// wireFactMetadata is what shareRemote hands the transport: the metadata
// that travels, plus the fact's replica marker (store.ViaKey). The marker
// never travels itself — both transports drop it — but they read it to
// claim the bytes as a replica (store.ReplicaClaimKey) and to leave a
// replica's author alone, so it must survive until they do.
func wireFactMetadata(meta map[string]string) map[string]string {
	out := wireMetadata(meta)
	if via := meta[store.ViaKey]; via != "" {
		if out == nil {
			out = map[string]string{}
		}
		out[store.ViaKey] = via
	}
	return out
}

// unshareRemote removes memberships from a foreign target and shares
// the unshare event (the tombstone) there. Same loud-failure contract
// as shareRemote.
func (p Publisher) unshareRemote(target string, ids []string, eventFact types.Fact) error {
	if p.Host != nil {
		for _, id := range ids {
			if err := p.Host.RemoveMembership(types.FactID(id), target); err != nil && !isAlreadyGone(err) {
				return err
			}
		}
		ev := eventFact
		return p.Host.AddMembership(ev.ID, target, &ev)
	}
	r, ok := defaultRemote()
	if !ok {
		return fmt.Errorf("target %q lives in another user's root, which needs a configured remote", target)
	}
	conn, ctx, cancel, err := dialRemote(r, p.ActorUser)
	if err != nil {
		return err
	}
	defer cancel()
	defer conn.Close()

	for _, id := range ids {
		// Tolerate an id this loop already removed on a prior attempt so a
		// retry after a mid-loop failure can finish.
		if err := conn.RemoveMembership(ctx, types.FactID(id), target); err != nil && !isAlreadyGone(err) {
			return err
		}
	}
	ev := eventFact
	return conn.AddMembership(ctx, eventFact.ID, target, &ev)
}

// PreviewShip reports what sharing these facts to target would actually
// publish, applying the same share-filters as Share but WITHOUT minting
// or persisting anything: redact/substitute rewrites appear in the
// returned content, and a fact a drop rule would block is returned in
// dropped rather than shipped. It backs `share show`'s "exact content"
// preview, so a redaction rule can't make the preview diverge from what
// actually goes out. Unlike evalShareFilters (which fails closed on the
// first drop), it collects every drop so the reviewer sees the full
// picture.
func (p Publisher) PreviewShip(facts []types.Fact, target string) (shipped []types.Fact, dropped []string, err error) {
	target = p.OwnTarget(target)
	_, projectName, _ := permissions.ParseProjectRef(target)
	filters := p.shareFilterSet(projectName)
	for _, f := range facts {
		matcher, err := filters(f)
		if err != nil {
			return nil, nil, fmt.Errorf("share filters unavailable (%v)", err)
		}
		filtered, ferr := matcher.Apply(p.collapsed(f))
		if ferr != nil {
			dropped = append(dropped, string(f.ID))
			continue
		}
		g := f
		g.Content = p.scrub(filtered)
		shipped = append(shipped, g)
	}
	return shipped, dropped, nil
}

// evalShareFilters runs the sharer's redaction rules over the span
// WITHOUT side effects: it returns the post-filter content per source
// fact. A drop-class hit blocks the whole share (fail closed) — and so
// does a failure to LOAD the rules: unreadable filters must never mean
// unfiltered sharing.
func (p Publisher) evalShareFilters(srcFacts []types.Fact, projectName string) ([]string, error) {
	filters := p.shareFilterSet(projectName)
	out := make([]string, len(srcFacts))
	for i, f := range srcFacts {
		matcher, err := filters(f)
		if err != nil {
			return nil, fmt.Errorf("share filters unavailable (%v) — refusing to share unfiltered", err)
		}
		// Collapse first: the filters judge what would actually ship, so
		// a drop rule that only matches left-out output doesn't block.
		// Paths are scrubbed after, so a rule written against a home
		// path still fires.
		filtered, ferr := matcher.Apply(p.collapsed(f))
		if ferr != nil {
			return nil, fmt.Errorf("share blocked by a drop rule (%v) on %s — nothing was shared", ferr, f.ID)
		}
		out[i] = p.scrub(filtered)
	}
	return out, nil
}

// shareFilterSet returns the .shmemignore rules for each fact shared
// into projectName: the rules of the project the fact came from (its
// primary membership), then the target project's, then the root's
// global rules and the built-in credential rules. Rules added to the
// source project after a fact was captured still apply when it is
// shared. Matchers are cached per source project for one share.
func (p Publisher) shareFilterSet(projectName string) func(types.Fact) (*ignore.Matcher, error) {
	root := p.Root
	if root == "" {
		root = projects.GetShmemRoot()
	}
	cache := map[string]*ignore.Matcher{}
	return func(f types.Fact) (*ignore.Matcher, error) {
		// A fact in no project came from the default project, whose rules
		// live in projects/default/ as capture reads them; a fact from
		// another account's space has no source rules here.
		src := f.Project
		switch {
		case projects.IsDefault(src):
			src = projects.DefaultProject
		case strings.Contains(src, "/"):
			src = ""
		}
		if m, ok := cache[src]; ok {
			return m, nil
		}
		m, err := ignore.LoadForTagsIn(root, src, projectName)
		if err != nil {
			return nil, err
		}
		cache[src] = m
		return m, nil
	}
}

// redactedByKey marks a fact the share filters minted. It is the
// author's own bookkeeping and never travels with the fact.
const redactedByKey = "redacted_by"

// mintFiltered mints a NEW private fact for every source whose content
// the filters changed — the cleaned fact is what's placed, the true
// capture stays private, and byte-identity between shared facts and
// local facts holds. Returns the outgoing span, a minted-id → source-id
// map, and human-readable notes.
func (p Publisher) mintFiltered(srcFacts []types.Fact, filtered []string) ([]types.Fact, map[string]string, []string, error) {
	var outgoing []types.Fact
	redactedFrom := map[string]string{}
	var notes []string
	for i, f := range srcFacts {
		if filtered[i] == f.Content {
			outgoing = append(outgoing, f)
			continue
		}
		redacted := p.standIn(f, filtered[i], "share-filter")
		// Provenance carries over: a redacted revision is still the
		// edited copy of its original (see ShippedAs).
		for _, k := range []string{"distilled_from", MetaEditedFrom} {
			if v := f.Metadata[k]; v != "" {
				redacted.Metadata[k] = v
			}
		}
		if err := p.insertLocal(redacted); err != nil {
			return nil, nil, nil, fmt.Errorf("minting redacted fact failed: %w", err)
		}
		redactedFrom[string(redacted.ID)] = string(f.ID)
		// A tool call that only lost its output was collapsed, not
		// redacted; say which, so a reader doesn't look for a rule.
		what := "redacted"
		if filtered[i] == p.ShipContent(f) {
			what = "tool output left out"
		}
		notes = append(notes, fmt.Sprintf("%s: %s → %s", what, f.ID, redacted.ID))
		outgoing = append(outgoing, redacted)
	}
	return outgoing, redactedFrom, notes, nil
}

// standIn is a new private fact holding content in place of f. It
// keeps f's place in its session (speaker, time, session, turn, agent),
// so a reader sees it where the original happened, among the span's
// other facts, and by whom. by names what made it (redacted_by).
func (p Publisher) standIn(f types.Fact, content, by string) types.Fact {
	s := types.Fact{
		ID:          types.NewFactID(),
		Content:     content,
		Source:      f.Source,
		Timestamp:   f.Timestamp,
		CallerUser:  p.ActorUser,
		CallerAgent: f.CallerAgent,
		Metadata:    map[string]string{redactedByKey: by},
	}
	if s.Timestamp.IsZero() {
		s.Timestamp = time.Now()
	}
	// A narrated line stays marked as narrated through a rewrite, so a
	// reader never takes shmem's paraphrase for the speaker's words.
	for _, k := range []string{"session_id", "turn_idx", types.MetaNarrated} {
		if v := f.Metadata[k]; v != "" {
			s.Metadata[k] = v
		}
	}
	return s
}

// standInSource is the fact f stands in for when f is a redacted
// nomination's stand-in (see MintStandIn), else "".
func standInSource(f types.Fact) string {
	if f.Metadata[redactedByKey] != shareRedaction {
		return ""
	}
	return f.Metadata["distilled_from"]
}

// shareRedaction marks a stand-in a redacted nomination ships.
const shareRedaction = "share-redaction"

// MintStandIn writes a stand-in for src holding content (see standIn),
// with src as its provenance (distilled_from), in src's project. A
// redacted nomination ships these in place of the facts it changed. A
// line the redaction left holding only a link's placeholder is dropped
// (see DropLonePlaceholders).
func (p Publisher) MintStandIn(src types.Fact, content string) (types.FactID, error) {
	s := p.standIn(src, DropLonePlaceholders(content, src.Content), shareRedaction)
	s.Metadata["distilled_from"] = string(src.ID)
	s.OwnerUser = p.Account
	s.Project = src.Project
	if err := p.insertLocal(s); err != nil {
		return "", err
	}
	return s.ID, nil
}

// MintNarrated writes one line of a narrated record as a fact in the
// place of src, the record it reports: speaker as narrated, time at
// (src's, nudged to keep the lines in order), src's session, turn,
// agent and project. It is marked narrated, so no surface takes it for
// anyone's own words, and carries span, the facts the narration was
// drafted from, as provenance (distilled_from). extra adds metadata.
func (p Publisher) MintNarrated(src types.Fact, speaker types.Source, content string, at time.Time, span []string, extra map[string]string) (types.FactID, error) {
	s := p.standIn(src, content, "narration")
	for k, v := range extra {
		s.Metadata[k] = v
	}
	s.Source = speaker
	if !at.IsZero() {
		s.Timestamp = at
	}
	s.Metadata[types.MetaNarrated] = "true"
	s.Metadata["distilled_from"] = strings.Join(span, ",")
	// The one fact this line narrates: a span's lines all name the whole
	// span above, which can't say whose narration a line is when only
	// part of a span was narrated (see ShippedAs). Author-side, like
	// distilled_from: the wire metadata allowlist leaves it out.
	s.Metadata[MetaNarratedFrom] = string(src.ID)
	s.OwnerUser = p.Account
	s.Project = src.Project
	if err := p.insertLocal(s); err != nil {
		return "", err
	}
	return s.ID, nil
}

// checkRedactedConflict rejects re-sharing a source fact whose cleaned
// stand-in is already actively shared to the target. Redacted shares
// mint a fresh id per share, so the source id never gains a membership —
// checkOwnConflict can't see them, and the ledger's redacted_source refs
// are the only dedup anchor.
//
// This runs over EVERY source id regardless of whether THIS share
// redacts. Keying it on the current call's redaction outcome missed the
// redact-then-unredact case: a fact shared redacted (stand-in F2 gets
// the membership, ledger records redacted_source=F), whose .shmemignore
// rule is then edited away, re-shared unredacted — checkOwnConflict sees
// no membership on F, and a redaction-gated check would skip entirely,
// so the raw content lands in the target alongside its own live redacted
// stand-in, defeating the redaction. Anchoring on the ledger's
// redacted_source for all sources closes that gap.
func (p Publisher) checkRedactedConflict(srcFacts []types.Fact, target string) error {
	sources := make(map[string]bool, len(srcFacts))
	for _, f := range srcFacts {
		sources[string(f.ID)] = true
		// A nomination's stand-in counts as its source: a second
		// redaction of a fact the target holds one of is refused too.
		if from := standInSource(f); from != "" {
			sources[from] = true
		}
	}
	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return err
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		return err
	}
	for _, e := range active {
		// An entry from before own-qualified targets were read as bare
		// names may carry the owner; it is the same project.
		if e.Unit != shares.UnitFact || p.OwnTarget(e.Target) != target {
			continue
		}
		if src := e.Refs["redacted_source"]; src != "" && sources[src] {
			return fmt.Errorf("%s is already shared to %s (as its redacted stand-in %s) — unshare it first to retract-and-replace", src, target, e.Selector)
		}
	}
	return nil
}

// buildEventFact renders a space-log event as a fact. Events carry only
// ids, counts, and the actor — NEVER content snippets: the log joins to
// the live fact for display, so retraction leaves no residue here.
func (p Publisher) buildEventFact(event string, factIDs []string) types.Fact {
	// OwnerUser stays empty here: the wire copy is canonicalized
	// against the live account by the push path (canonicalAuthor), and
	// a pre-stamped cached account that has drifted from the token's
	// live identity would read as someone else's fact and fail the
	// server's self-attribution check. Only the locally-inserted copy
	// needs the stamp — see stampEventOwner.
	return EventFact(event, p.ActorUser, factIDs)
}

// EventFact renders a space-log event (event "share" or "unshare") as
// a fact, attributed to actor. It is the one wire format for events:
// clients write it through the share flows, and the server writes it
// in-process when a delete retracts facts from a shared space, so every
// subscriber's sweep (sync.ApplyShareEvents) consumes both the same way.
// The fact carries no project; the writer places it in the space.
func EventFact(event, actor string, factIDs []string) types.Fact {
	content := fmt.Sprintf("[share-event] %s %d fact(s) by %s", event, len(factIDs), actor)
	meta := map[string]string{
		"kind":     "share-event",
		"event":    event,
		"fact_ids": strings.Join(factIDs, ","),
		"count":    strconv.Itoa(len(factIDs)),
		"actor":    actor,
	}
	return types.Fact{
		ID:         types.NewFactID(),
		Content:    content,
		Source:     types.SourceTool,
		Timestamp:  time.Now(),
		CallerUser: actor,
		Metadata:   meta,
	}
}

// DeleteEventFacts renders the delete events for facts just deleted
// from a root (sync.DeleteEvent; see internal/sync/deletes.go): id-only
// facts, one per deleteBatch ids, attributed to and owned by actor, the
// root's owner. Written into the root the facts left, they reach the
// owner's other machines through the own-root pull, which deletes
// their copies.
func DeleteEventFacts(actor string, factIDs []string) []types.Fact {
	var out []types.Fact
	for start := 0; start < len(factIDs); start += deleteBatch {
		ev := EventFact(sync.DeleteEvent, actor, factIDs[start:min(start+deleteBatch, len(factIDs))])
		ev.OwnerUser = actor
		out = append(out, ev)
	}
	return out
}

// UnsyncEventFacts renders the unsync events for facts that just left
// project on the account (unsync_project) while staying there in other
// projects (sync.UnsyncEvent): id-only facts naming the project in
// metadata, one per deleteBatch ids, attributed to and owned by actor.
// They reach the owner's other machines through the own-root pull,
// which takes the facts out of the project there.
func UnsyncEventFacts(actor, project string, factIDs []string) []types.Fact {
	var out []types.Fact
	for start := 0; start < len(factIDs); start += deleteBatch {
		ev := EventFact(sync.UnsyncEvent, actor, factIDs[start:min(start+deleteBatch, len(factIDs))])
		ev.Metadata[sync.UnsyncedProjectKey] = project
		ev.OwnerUser = actor
		out = append(out, ev)
	}
	return out
}

// stampEventOwner sets the canonical owner on the locally-inserted
// copy of an event fact. The insert happens on the raw MemoryDB inside
// withLocalDB — it cannot go through sync.InsertFact (the share flow
// places the fact remotely itself, server-first, into the target
// project), so without this stamp the store's writer-is-owner fallback
// mints one device-owned fact per share. Empty (local-only mode, or an
// account never learned) keeps that fallback.
func (p Publisher) stampEventOwner(f types.Fact) types.Fact {
	if f.OwnerUser == "" {
		f.OwnerUser = p.Account
	}
	if f.OwnerUser == "" {
		f.OwnerUser = sync.CachedAccount("")
	}
	return f
}

// MintFact writes one new fact into the local store (through hosted
// sync when configured, so the mint reaches the user's own server
// root). project is the fact's initial membership ("" = default);
// metadata carries markers like distilled_from. at is the fact's time,
// now when zero. Returns the new id.
func (p Publisher) MintFact(content, project string, metadata map[string]string, at time.Time) (types.FactID, error) {
	if at.IsZero() {
		at = time.Now()
	}
	f := types.Fact{
		ID:         types.NewFactID(),
		Content:    content,
		Source:     types.SourceLLM,
		Timestamp:  at,
		CallerUser: p.ActorUser,
		OwnerUser:  p.Account,
		Project:    project,
		Metadata:   metadata,
	}
	if err := p.insertLocal(f); err != nil {
		return "", err
	}
	return f.ID, nil
}

// LoadFacts loads facts by id from the local store, erroring on any
// missing id. Exported for CLI/tool surfaces that render before
// sharing.
func (p Publisher) LoadFacts(ids []string) ([]types.Fact, error) {
	return p.getFacts(ids)
}

// Snippet renders a short one-line handle for a fact. Exported for
// display surfaces.
func Snippet(f types.Fact) string { return factSnippet(f) }

// PlacedIn reports whether fact is a member of the own project target,
// whether or not the project is shared with anyone. SharesOf counts only
// grant-bearing projects; undoing a share needs the membership itself,
// since a share to a project nobody can read still files the fact there.
func (p Publisher) PlacedIn(factID, target string) (bool, error) {
	target = p.OwnTarget(target)
	var in bool
	var oerr error
	p.withLocalDB(func(memDB *db.MemoryDB) {
		ms, err := memDB.Store.MembershipsOf(types.FactID(factID))
		if err != nil {
			oerr = err
			return
		}
		for _, m := range ms {
			in = in || m.Project == target
		}
	})
	return in, oerr
}

// PlacedSpan is SpanOf by membership rather than by shared space: the
// facts the share of factID into target placed together, those still in
// target. A share is refused into a project a fact is already in, so
// these are exactly what that share added.
func (p Publisher) PlacedSpan(factID, target string) []string {
	target = p.OwnTarget(target)
	ids := []string{factID}
	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return ids
	}
	entries, err := ledger.List(shares.Filter{Unit: shares.UnitFact, Selector: factID, Target: target, Action: shares.ActionPublish, Limit: 1})
	ledger.Close()
	if err != nil || len(entries) == 0 || len(entries[0].SourceIDs) <= 1 {
		return ids
	}
	ids = nil
	for _, id := range entries[0].SourceIDs {
		if in, err := p.PlacedIn(id, target); err == nil && in {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return []string{factID}
	}
	return ids
}

// SpanOf resolves the full span a fact was shared with into a target:
// the ledger's publish entry records its SourceIDs. Only span members
// still in the target are returned (some may already be individually
// unshared). Falls back to just the fact itself — half a story is
// worse than none, so retraction surfaces default to the whole span.
func (p Publisher) SpanOf(factID, target string) []string {
	target = p.OwnTarget(target)
	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return []string{factID}
	}
	entries, err := ledger.List(shares.Filter{Unit: shares.UnitFact, Selector: factID, Target: target, Action: shares.ActionPublish, Limit: 1})
	ledger.Close()
	if err != nil || len(entries) == 0 || len(entries[0].SourceIDs) <= 1 {
		return []string{factID}
	}
	var ids []string
	for _, id := range entries[0].SourceIDs {
		ms, merr := p.SharesOf(id)
		if merr != nil {
			continue
		}
		for _, m := range ms {
			if m.Project == target {
				ids = append(ids, id)
				break
			}
		}
	}
	if len(ids) == 0 {
		return []string{factID}
	}
	return ids
}

// ErrFactNotFound is returned (wrapped) when a fact id names no fact in
// the Publisher's root, as distinct from a failure to read the store.
var ErrFactNotFound = errors.New("fact not found")

// ErrReadNotShareable is why a share of a read fact is refused.
var ErrReadNotShareable = errors.New("reads are not shared")

// RefuseReads returns an error naming the read facts among facts, if any:
// a read (an agent asking shmem for memory) stays in its owner's account,
// since its answer can quote facts others shared with them
// (readfact.Shareable).
func RefuseReads(facts []types.Fact) error {
	var ids []string
	for _, f := range facts {
		if !readfact.Shareable(f.Metadata) {
			ids = append(ids, string(f.ID))
		}
	}
	switch len(ids) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%w: fact %s is a read, an agent asking shmem for memory, and reads stay in your own account (the answer can quote what others shared with you); share the facts it was answered from instead", ErrReadNotShareable, ids[0])
	}
	return fmt.Errorf("%w: facts %s are reads, an agent asking shmem for memory, and reads stay in your own account (the answers can quote what others shared with you); share the facts they were answered from instead", ErrReadNotShareable, strings.Join(ids, ", "))
}

// getFacts loads facts by id from the local store, erroring on any
// missing id (ErrFactNotFound).
func (p Publisher) getFacts(ids []string) ([]types.Fact, error) {
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	defer memDB.Close()
	factIDs := make([]types.FactID, len(ids))
	for i, s := range ids {
		factIDs[i] = types.FactID(s)
	}
	facts, err := memDB.Store.GetMany(factIDs)
	if err != nil {
		return nil, err
	}
	if len(facts) != len(ids) {
		return nil, fmt.Errorf("%w: resolved %d of %d facts — check the ids with 'shmem share' (status); for a nomination id (n-…) use 'shmem share show <n-id>'", ErrFactNotFound, len(facts), len(ids))
	}
	// GetMany may reorder; restore the caller's order so redaction
	// notes and ledger snippets line up.
	byID := make(map[types.FactID]types.Fact, len(facts))
	for _, f := range facts {
		byID[f.ID] = f
	}
	ordered := make([]types.Fact, len(ids))
	for i, id := range factIDs {
		ordered[i] = byID[id]
	}
	return ordered, nil
}

// withLocalDB opens the local db, runs fn, and closes. Errors opening
// are swallowed — callers that need them use getFacts/insertLocal.
func (p Publisher) withLocalDB(fn func(*db.MemoryDB)) {
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return
	}
	defer memDB.Close()
	fn(memDB)
}

// insertLocal inserts one fact through the hosted sync layer when a
// default remote is configured (so the mint reaches the user's own
// server root), else plain local insert.
func (p Publisher) insertLocal(f types.Fact) error {
	if p.Host != nil {
		return p.Host.InsertFact(f)
	}
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return err
	}
	defer memDB.Close()
	if synced, closer := sync.OpenHosted(memDB, ""); synced != nil {
		defer closer()
		if _, err := synced.InsertFact(f); err != nil {
			return err
		}
	} else if _, err := memDB.InsertFact(f); err != nil {
		return err
	}
	return memDB.Save()
}

// ensureOwnProject creates an own target project when missing —
// locally always, and on the default remote when hosted mode is
// configured (cross-user readers need the project directory to exist
// for the permission check). It never grants access: who can read the
// project is a separate, deliberate act (`shmem project share`).
func (p Publisher) ensureOwnProject(name string) error {
	if p.Host != nil {
		path, err := p.projectPath(name)
		if err != nil {
			return fmt.Errorf("create project %q: %w", name, err)
		}
		return os.MkdirAll(path, 0700)
	}
	if _, err := projects.CreateProject(name, "Shared space"); err != nil &&
		!strings.Contains(err.Error(), "already exists") {
		return fmt.Errorf("create project %q: %w", name, err)
	}
	// A project local-only here isn't created on the account.
	if r, ok := defaultRemote(); ok && !scope.StaysLocal(name) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = remotedb.CallToolOnce(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()}, "create_project", map[string]any{
			"name": name, "description": "Shared space",
		})
	}
	return nil
}

// grantWarningFor reports when an own target has no group grants —
// the share worked, but no one can read it until the owner grants
// access. Local mode reads .permissions.json; hosted mode asks the
// server (best-effort: no answer, no warning).
func (p Publisher) grantWarningFor(projectName string) string {
	warning := fmt.Sprintf("no one has been granted access to %q yet — add readers with: shmem project share %s -g <owner/group> -p r (rw to let them share into it too)",
		projectName, projectName)

	// The local permissions file is authoritative in local mode and a
	// maintained mirror in hosted mode (project share/unshare keep it in
	// sync), so check it first — no wire call, and no coupling to the
	// remote project_info tool's display text across a version-skewed
	// client/server pair.
	if projectPath, err := p.projectPath(projectName); err == nil {
		if pp, err := permissions.LoadProjectPermissions(projectPath); err == nil && pp != nil && len(pp.Grants) > 0 {
			return ""
		}
	}
	if r, ok := p.remote(); ok {
		// The mirror can be missing (grant made from another machine):
		// fall back to asking the server, staying quiet when the answer
		// is unparseable rather than nagging wrongly.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		out, err := remotedb.CallToolOnce(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()}, "project_info", map[string]any{"name": projectName})
		if err != nil {
			return ""
		}
		if strings.Contains(out, "shared: group=") {
			return ""
		}
	}
	return warning
}

// FactSnippet is factSnippet, for a view built outside a Publisher.
func FactSnippet(f types.Fact) string { return factSnippet(f) }

// NarrationHeadline splits a narration's first line into the headline
// it leads with ("# <title>") and the line itself. Only a fact marked
// narrated is split: elsewhere a leading "# " is the speaker's own text.
// ok is false when f carries no headline; then body is its content.
func NarrationHeadline(f types.Fact) (title, body string, ok bool) {
	if !types.IsNarrated(f) {
		return "", f.Content, false
	}
	rest, found := strings.CutPrefix(f.Content, "# ")
	if !found {
		return "", f.Content, false
	}
	t, b, found := strings.Cut(rest, "\n")
	if !found {
		return "", f.Content, false
	}
	return strings.TrimSpace(t), b, true
}

// WithHeadline is a narration's first line led by its headline, the
// form NarrationHeadline splits. A reader's title for the share is its
// earliest fact's first line, so this is how the headline reaches
// readers in other accounts: as content the share filters and the share
// check read, not as metadata that would skip them.
func WithHeadline(title, line string) string {
	title = strings.Join(strings.Fields(title), " ")
	if title == "" {
		return line
	}
	return "# " + title + "\n" + line
}

// ShareTitle is the title of a share of facts, for readers with no
// headline of their own: the first line of the earliest fact that is
// not a captured tool call (see IsToolCall), since "[Bash] cd …" says
// nothing about the moment. A subagent's report is titled by its own
// first line, not the tag it is wrapped in (see titleLine). When every
// fact is a call it is the earliest fact's first line. "" when facts is
// empty: the caller says what a share with nothing left to read looks
// like.
func ShareTitle(facts []types.Fact) string {
	if len(facts) == 0 {
		return ""
	}
	ordered := slices.Clone(facts)
	slices.SortStableFunc(ordered, func(a, b types.Fact) int { return a.Timestamp.Compare(b.Timestamp) })
	for _, f := range ordered {
		if !IsToolCall(f) {
			if t := titleLine(f); t != "" {
				return t
			}
		}
	}
	return factSnippet(ordered[0])
}

// bareTagRe matches a line that is only a bracketed tag, such as the
// "[SubagentHandback]" or "[Subagent hand-back]" a report ships under
// once its wrapping is tidied away (see TidyHandback).
var bareTagRe = regexp.MustCompile(`^\[[^\]\n]+\]$`)

// titleLine is f's first line as a title: a subagent's report read
// without its wrapping, and a first line that is only a tag skipped for
// the next line that says something.
func titleLine(f types.Fact) string {
	content := f.Content
	if tidied, ok := TidyHandback(f); ok {
		content = tidied
	}
	lines := strings.Split(strings.TrimSpace(content), "\n")
	for i, ln := range lines {
		ln = strings.TrimSpace(ln)
		if ln == "" || (i == 0 && bareTagRe.MatchString(ln)) {
			continue
		}
		return factSnippet(types.Fact{Content: ln})
	}
	return factSnippet(f)
}

// factSnippet renders a short one-line handle for a fact: its first
// line, truncated.
func factSnippet(f types.Fact) string {
	line := f.Content
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(strings.TrimLeft(line, "# "))
	r := []rune(line)
	if len(r) > 80 {
		return string(r[:79]) + "…"
	}
	return line
}

// NormalizeGroup renders a group reference for ledger project-grant
// entries ("group:owner/name").
func NormalizeGroup(s string) string {
	if strings.HasPrefix(s, "group:") {
		return s
	}
	return "group:" + s
}

// dialRemote opens a session against a remote with the standard share
// budget. Callers must cancel and Close.
//
// authorStamp is the local author identity this connection may
// canonicalize to the account identity — and only that one, so
// re-sharing a fact someone else authored cannot rewrite its author.
func dialRemote(r remotes.Remote, authorStamp string) (*remotedb.RemoteMemoryDB, context.Context, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), AuthorStamp: authorStamp})
	if err != nil {
		cancel()
		return nil, nil, nil, fmt.Errorf("connect to remote: %w", err)
	}
	return conn, ctx, cancel, nil
}

// --- Read surfaces: one implementation the CLI and the MCP tools
// both render, so the log and visibility views can't drift. ---

// LogEntry is one row of the shared-fact history — a share or unshare
// event, joined to the LIVE fact for its snippet (a retracted fact
// renders "(retracted)", leaving no content residue).
type LogEntry struct {
	When  time.Time `json:"when"`
	Actor string    `json:"actor"` // the author stamp (device-qualified)
	// Person is who the event belongs to — the owning account, falling
	// back to the stamp (types.Fact.Person) — so one person's devices
	// read as one person.
	Person  string   `json:"person,omitempty"`
	Event   string   `json:"event"` // share | unshare
	FactID  string   `json:"fact_id"`
	FactIDs []string `json:"fact_ids,omitempty"` // the full span
	Count   string   `json:"count,omitempty"`
	Target  string   `json:"target"`
	Snippet string   `json:"snippet"`
	// Title is the headline of the nomination this share came from,
	// from the private ledger: set only for your own shares of a
	// nomination, so it never reaches teammates.
	Title   string `json:"title,omitempty"`
	Private bool   `json:"private,omitempty"` // a private judgment (discard, forget)
}

// Heading is how to name the entry in a list: the nomination's title
// when it has one, else the snippet.
func (e LogEntry) Heading() string {
	if e.Title != "" {
		return e.Title
	}
	return e.Snippet
}

// ShareLog returns the history of shared facts across every space held
// locally (own and swept), newest first. project filters to one space;
// a non-zero since drops entries older than it; includePrivate folds in
// the private ledger's discard and forget judgments (which never leave
// this machine). Events carry ids only — snippets are joined from the live
// fact here, so retraction leaves no residue.
func (p Publisher) ShareLog(project string, since time.Time, includePrivate bool) ([]LogEntry, error) {
	project = p.OwnTarget(project)
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil, err
	}
	facts, err := memDB.Store.All()
	memDB.Close()
	if err != nil {
		return nil, err
	}

	live := make(map[string]types.Fact, len(facts))
	for _, f := range facts {
		live[string(f.ID)] = f
	}
	// A share is titled from the facts of it this machine holds: a
	// reader still syncing may hold some and not others. Only a share
	// with none of its facts left reads as retracted.
	snippet := func(ids []string) string {
		var held []types.Fact
		for _, id := range ids {
			if f, ok := live[id]; ok {
				held = append(held, f)
			}
		}
		if len(held) == 0 {
			return "(retracted)"
		}
		return ShareTitle(held)
	}

	titles := p.nominationTitles()
	var out []LogEntry
	for _, f := range facts {
		// A delete or unsync event is bookkeeping for the account's own
		// machines, not sharing history, and names facts never shared.
		if f.Metadata["kind"] != "share-event" || sync.IsOwnRootEvent(f) {
			continue
		}
		if project != "" && f.Project != project {
			continue
		}
		if f.Timestamp.Before(since) {
			continue
		}
		ids := splitFactIDs(f.Metadata["fact_ids"])
		head := ""
		if len(ids) > 0 {
			head = ids[0]
		}
		out = append(out, LogEntry{
			When: f.Timestamp, Actor: f.Metadata["actor"], Person: f.Person(), Event: f.Metadata["event"],
			FactID: head, FactIDs: ids, Count: f.Metadata["count"], Target: f.Project,
			Snippet: snippet(ids),
		})
		if out[len(out)-1].Snippet != "(retracted)" {
			// A retracted share keeps no title either: deleting the
			// facts leaves nothing of them on screen.
			out[len(out)-1].Title = titles.of(p.OwnTarget(f.Project), ids)
		}
	}

	if includePrivate {
		if ledger, lerr := shares.OpenAt(p.Loc()); lerr == nil {
			for action, event := range map[shares.Action]string{
				shares.ActionNominationDiscard:  "discard",
				shares.ActionNominationForget:   "forget",
				shares.ActionNominationRetarget: "retarget",
			} {
				entries, eerr := ledger.List(shares.Filter{Action: action})
				if eerr != nil {
					continue
				}
				for _, e := range entries {
					if e.Timestamp.Before(since) {
						continue
					}
					le := LogEntry{
						When: e.Timestamp, Actor: e.ActorUser, Event: event,
						FactID: e.Selector, Snippet: e.Refs["title"], Private: true,
					}
					if action == shares.ActionNominationRetarget {
						// Where it was aimed before and after; "" when there
						// was no default target to resolve to.
						name := func(t string) string { return cmp.Or(t, "no target") }
						le.Target = name(e.Refs["from"]) + " → " + name(e.Refs["to"])
					}
					out = append(out, le)
				}
			}
			ledger.Close()
		}
	}

	sort.Slice(out, func(i, j int) bool { return out[i].When.After(out[j].When) })
	return out, nil
}

// nominationTitles holds the titles of your own nomination shares,
// from the private ledger's nomination-share entries, keyed by the
// first fact each placed. A share event takes a title only from an
// entry that placed exactly the facts it names, so a later share of
// some of the same facts by id, with no nomination, keeps its
// first-line title. An entry with no target (backfilled from an
// unaimed nomination, whose destination staging never recorded)
// matches a share of those facts to any target, after any entry for
// that target. Newest first, as the ledger lists them.
type nominationTitles map[string][]nominationTitle

type nominationTitle struct {
	target string
	ids    []string // sorted
	title  string
}

func (p Publisher) nominationTitles() nominationTitles {
	out := nominationTitles{}
	ledger, err := shares.OpenAt(p.Loc())
	if err != nil {
		return out
	}
	defer ledger.Close()
	entries, err := ledger.List(shares.Filter{Action: shares.ActionNominationShare})
	if err != nil {
		return out
	}
	for _, e := range entries {
		title := e.Refs["title"]
		if title == "" || len(e.SourceIDs) == 0 {
			continue
		}
		target := e.Target
		if target != "" {
			target = p.OwnTarget(target)
		}
		ids := slices.Clone(e.SourceIDs)
		slices.Sort(ids)
		out[ids[0]] = append(out[ids[0]], nominationTitle{target: target, ids: ids, title: title})
	}
	return out
}

// of returns the title for a share event that placed ids in target,
// or "".
func (t nominationTitles) of(target string, ids []string) string {
	if len(ids) == 0 {
		return ""
	}
	sorted := slices.Clone(ids)
	slices.Sort(sorted)
	for _, tg := range []string{target, ""} {
		for _, n := range t[sorted[0]] {
			if n.target == tg && slices.Equal(n.ids, sorted) {
				return n.title
			}
		}
	}
	return ""
}

// Placement is one audience-bearing membership of a fact: the space it
// sits in, who can read it there (grants), and who placed it when.
type Placement struct {
	Project  string   `json:"project"`
	Audience []string `json:"audience,omitempty"` // group (perms) entries; empty for foreign refs
	// Actor and TS are unknown for a placement seen through a grant
	// (a fact shared to the caller), and left out rather than zero.
	Actor string    `json:"actor,omitempty"`
	TS    time.Time `json:"ts,omitzero"`
}

// Visibility answers "where is this fact visible right now" — computed
// live from the memberships relation joined with each project's grants,
// never replayed from history.
type Visibility struct {
	FactID     string      `json:"fact_id"`
	Snippet    string      `json:"snippet"`
	Content    string      `json:"content"` // the fact's full body, for review alongside where it's visible
	Placements []Placement `json:"placements"`
}

// VisibilityOf resolves a fact's current audience-bearing placements.
func (p Publisher) VisibilityOf(factID string) (Visibility, error) {
	v := Visibility{FactID: factID}
	facts, err := p.LoadFacts([]string{factID})
	if err != nil {
		return v, err
	}
	v.Snippet = factSnippet(facts[0])
	v.Content = facts[0].Content
	memberships, err := p.SharesOf(factID)
	if err != nil {
		return v, err
	}
	for _, m := range memberships {
		v.Placements = append(v.Placements, Placement{
			Project: m.Project, Audience: p.AudienceOf(m.Project), Actor: m.Actor, TS: m.TS,
		})
	}
	return v, nil
}

// AudienceOf lists who can read an own project — its group grants as
// "owner/group (perms)" entries. A foreign ref returns nil: the owner's
// grants live on their root, not here.
func AudienceOf(project string) []string {
	return NewPublisher().AudienceOf(project)
}

// AudienceOf is the package-level AudienceOf for a project of the
// Publisher's root.
func (p Publisher) AudienceOf(project string) []string {
	project = p.OwnTarget(project)
	if _, _, isForeign := permissions.ParseProjectRef(project); isForeign {
		return nil
	}
	projectPath, err := p.projectPath(project)
	if err != nil {
		return nil
	}
	pp, err := permissions.LoadProjectPermissions(projectPath)
	if err != nil || pp == nil || len(pp.Grants) == 0 {
		return nil
	}
	var groups []string
	for _, g := range pp.Grants {
		groups = append(groups, g.Group+" ("+g.Perms+")")
	}
	return groups
}

// splitFactIDs parses a comma-joined id list, trimming and dropping
// empties.
func splitFactIDs(list string) []string {
	var out []string
	for _, id := range strings.Split(list, ",") {
		if id = strings.TrimSpace(id); id != "" {
			out = append(out, id)
		}
	}
	return out
}

func defaultRemote() (remotes.Remote, bool) {
	store, err := remotes.Load()
	if err != nil {
		return remotes.Remote{}, false
	}
	return store.DefaultRemote()
}
