package sharing

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	shsync "github.com/second-moment-ai/shmem/internal/sync"
)

// Target validation (issue #439). A rule or nomination can aim at a
// foreign ref ("owner/name") the server has never heard of — a typo, or
// a bare username where the server knows the full account identity
// ("dan/shmem-team" for "dan@secondmoment.ai/shmem-team"). Nothing used
// to check that before share time, the one moment the user is committed
// to the act. The resolver classifies a target against the remote's
// shared-project listing so every earlier surface (scan, rules, status)
// can warn first.
//
// The identity rules from the owner_user work apply here too: the
// server is the sole authority on identities, so the client never
// rewrites a target it cannot verify — it suggests, and when the
// listing is unavailable it reports "unverifiable", never "invalid".

// A target may also spell out the caller's own account as its owner
// ("alice@example.com/team-notes", or by the identity prefix,
// "alice/team-notes"): a rules file written for a whole team names the
// space the same way for its owner as for everyone else. That is the
// owner's own project, not a foreign one, and every surface reads it as
// the bare name (OwnTarget), so it resolves, shares, dedups and groups
// exactly as "team-notes" does.

// OwnTarget returns target as the bare project name when its owner part
// is account, the caller's own, written in full or as its identity
// prefix (the part before the @). Any other target, and every target
// when account is unknown, is returned as given.
//
// The prefix spelling is the one suggestRef accepts. Where an account
// whose whole identity is that prefix also exists ("alice" beside
// "alice@example.com"), the short spelling reads as the caller's own;
// the other account's project is reached by no other spelling, so a
// server mixing the two forms should write owners in full.
func OwnTarget(target, account string) string {
	owner, name, qualified := permissions.ParseProjectRef(target)
	if !qualified || account == "" || owner == "" || name == "" {
		return target
	}
	if owner == account || strings.HasPrefix(account, owner+"@") {
		return name
	}
	return target
}

// OwnTarget is the package-level OwnTarget for the Publisher's account:
// the one it was given, else on a client the one its root last synced
// as.
func (p Publisher) OwnTarget(target string) string {
	if !strings.Contains(target, "/") {
		return target
	}
	account := p.Account
	if account == "" && p.Host == nil {
		account = shsync.LastAccount()
	}
	return OwnTarget(target, account)
}

// TargetStatus classifies how a share target resolved.
type TargetStatus int

const (
	// TargetOwn is a bare name, or the user's own account as owner: a
	// project in the user's own root, auto-created on first share —
	// always valid.
	TargetOwn TargetStatus = iota
	// TargetKnown is a foreign ref the remote lists for this user.
	TargetKnown
	// TargetUnknown is a foreign ref the remote answered about and does
	// NOT list — a share aimed at it is dead on arrival.
	TargetUnknown
	// TargetUnverifiable means the listing is unavailable: no remote
	// configured, unreachable, or the call failed. The server stays the
	// authority — callers must treat this as "cannot say", not invalid.
	TargetUnverifiable
)

// TargetCheck is one target's classification plus the material for an
// actionable message when it is unknown.
type TargetCheck struct {
	Status TargetStatus
	// Suggestion is the fully-qualified ref an unknown target most
	// plausibly meant ("" when no unambiguous near-match exists).
	Suggestion string
	// Reachable lists the foreign refs the remote reports for this
	// user (set only when Status is TargetUnknown).
	Reachable []string
}

// Hint renders the actionable half of an unknown-target message: the
// suggestion when there is one, else the reachable spellings.
func (c TargetCheck) Hint() string {
	if c.Suggestion != "" {
		return fmt.Sprintf("did you mean %q?", c.Suggestion)
	}
	if len(c.Reachable) > 0 {
		return "foreign projects you can reach: " + strings.Join(c.Reachable, ", ")
	}
	return "no foreign projects are shared with you"
}

// targetListTimeout bounds the listing fetch: validation is advisory
// (warnings, status annotations), so an unreachable remote must degrade
// to unverifiable quickly, not hang an interactive command on the full
// dial timeout.
const targetListTimeout = 5 * time.Second

// TargetResolver classifies share targets, fetching the remote's
// shared-project listing at most once (on the first foreign target) and
// caching it for the resolver's lifetime. Zero foreign targets = zero
// network calls.
type TargetResolver struct {
	// own maps a target naming the caller's own account to its bare
	// name (see OwnTarget); nil leaves targets as given.
	own   func(string) string
	fetch func() ([]string, bool)
	once  sync.Once
	refs  []string
	ok    bool
}

// NewTargetResolver builds a resolver backed by the default remote's
// shared-project listing.
func NewTargetResolver() *TargetResolver {
	return &TargetResolver{fetch: fetchReachableRefs}
}

// TargetResolver builds the resolver for this Publisher's account: its
// Host's listing on the server, else the default remote's.
func (p Publisher) TargetResolver() *TargetResolver {
	r := NewTargetResolver()
	if p.Host != nil {
		r = NewTargetResolverFunc(p.Host.SharedProjects)
	}
	r.own = p.OwnTarget
	return r
}

// NewTargetResolverFunc injects the listing — tests, or a caller that
// already holds it. ok=false means unverifiable.
func NewTargetResolverFunc(fetch func() ([]string, bool)) *TargetResolver {
	return &TargetResolver{fetch: fetch}
}

// Check classifies one share target.
func (r *TargetResolver) Check(target string) TargetCheck {
	if r.own != nil {
		target = r.own(target)
	}
	owner, name, isForeign := permissions.ParseProjectRef(target)
	if !isForeign {
		return TargetCheck{Status: TargetOwn}
	}
	r.once.Do(func() { r.refs, r.ok = r.fetch() })
	if !r.ok {
		return TargetCheck{Status: TargetUnverifiable}
	}
	for _, ref := range r.refs {
		if ref == target {
			return TargetCheck{Status: TargetKnown}
		}
	}
	return TargetCheck{
		Status:     TargetUnknown,
		Suggestion: suggestRef(r.refs, owner, name),
		Reachable:  r.refs,
	}
}

// suggestRef proposes the reachable ref an unknown owner/name most
// plausibly meant: same project name, and the written owner either
// matches the listed owner or is its identity prefix ("dan" for
// "dan@secondmoment.ai"). Exactly one candidate suggests; any ambiguity
// suggests nothing — the client never guesses which account the user
// meant, it only points at a spelling the user can confirm.
func suggestRef(refs []string, owner, name string) string {
	var match string
	for _, ref := range refs {
		refOwner, refName, _ := permissions.ParseProjectRef(ref)
		if refName != name {
			continue
		}
		if refOwner != owner && !strings.HasPrefix(refOwner, owner+"@") {
			continue
		}
		if match != "" {
			return ""
		}
		match = ref
	}
	return match
}

// fetchReachableRefs asks the default remote which cross-user projects
// this user can reach. ok=false (unverifiable) without a remote or when
// the call fails.
func fetchReachableRefs() ([]string, bool) {
	r, ok := defaultRemote()
	if !ok {
		return nil, false
	}
	ctx, cancel := context.WithTimeout(context.Background(), targetListTimeout)
	defer cancel()
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer()})
	if err != nil {
		return nil, false
	}
	defer conn.Close()
	refs, err := conn.ListSharedProjects(ctx)
	if err != nil {
		return nil, false
	}
	sort.Strings(refs)
	return refs, true
}
