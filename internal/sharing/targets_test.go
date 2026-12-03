package sharing

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/db"
)

func fixedRefs(refs ...string) func() ([]string, bool) {
	return func() ([]string, bool) { return refs, true }
}

func TestTargetResolverOwnNamesNeverTouchTheRemote(t *testing.T) {
	r := NewTargetResolverFunc(func() ([]string, bool) {
		t.Fatal("a bare own-root name must not fetch the listing")
		return nil, false
	})
	if chk := r.Check("team-memories"); chk.Status != TargetOwn {
		t.Errorf("bare name: %+v", chk)
	}
}

func TestTargetResolverKnownAndUnknown(t *testing.T) {
	r := NewTargetResolverFunc(fixedRefs("dan@secondmoment.ai/shmem-team", "eve/notes"))
	if chk := r.Check("dan@secondmoment.ai/shmem-team"); chk.Status != TargetKnown {
		t.Errorf("listed ref: %+v", chk)
	}
	chk := r.Check("dan/shmem-team")
	if chk.Status != TargetUnknown {
		t.Fatalf("unlisted ref: %+v", chk)
	}
	if chk.Suggestion != "dan@secondmoment.ai/shmem-team" {
		t.Errorf("bare owner must suggest the qualified spelling, got %q", chk.Suggestion)
	}
	if !strings.Contains(chk.Hint(), `did you mean "dan@secondmoment.ai/shmem-team"?`) {
		t.Errorf("hint: %q", chk.Hint())
	}
}

func TestTargetResolverUnverifiableWhenListingFails(t *testing.T) {
	r := NewTargetResolverFunc(func() ([]string, bool) { return nil, false })
	if chk := r.Check("dan/shmem-team"); chk.Status != TargetUnverifiable {
		t.Errorf("failed listing must be unverifiable, not unknown: %+v", chk)
	}
}

func TestTargetResolverFetchesOnce(t *testing.T) {
	calls := 0
	r := NewTargetResolverFunc(func() ([]string, bool) {
		calls++
		return []string{"eve/notes"}, true
	})
	r.Check("a/b")
	r.Check("c/d")
	r.Check("eve/notes")
	if calls != 1 {
		t.Errorf("listing fetched %d times, want 1", calls)
	}
}

func TestSuggestRef(t *testing.T) {
	refs := []string{
		"dan@secondmoment.ai/shmem-team",
		"eve@secondmoment.ai/shmem-team",
		"dan@secondmoment.ai/perf-notes",
	}
	cases := []struct {
		owner, name, want string
	}{
		{"dan", "shmem-team", "dan@secondmoment.ai/shmem-team"}, // identity prefix
		{"dan", "perf-notes", "dan@secondmoment.ai/perf-notes"},
		{"bob", "shmem-team", ""},   // wrong owner: never guess an account
		{"dan", "nonexistent", ""},  // no such project
		{"danny", "shmem-team", ""}, // "danny" is not a prefix-at-@ of "dan@..."
	}
	for _, c := range cases {
		if got := suggestRef(refs, c.owner, c.name); got != c.want {
			t.Errorf("suggestRef(%s/%s) = %q, want %q", c.owner, c.name, got, c.want)
		}
	}
	// Ambiguity suggests nothing: two accounts both starting "e" — only
	// reachable listing lines, no guessed identity.
	amb := []string{"e@a.com/x", "e@b.com/x"}
	if got := suggestRef(amb, "e", "x"); got != "" {
		t.Errorf("ambiguous owners must not suggest, got %q", got)
	}
}

func TestSuggestRefExactOwnerMatch(t *testing.T) {
	refs := []string{"dan@secondmoment.ai/perf-notes"}
	if got := suggestRef(refs, "dan@secondmoment.ai", "perf-notes"); got != "dan@secondmoment.ai/perf-notes" {
		t.Errorf("exact owner: %q", got)
	}
}

func TestHintFallsBackToListing(t *testing.T) {
	chk := TargetCheck{Reachable: []string{"eve/notes"}}
	if h := chk.Hint(); !strings.Contains(h, "eve/notes") {
		t.Errorf("hint should list reachable refs: %q", h)
	}
	empty := TargetCheck{}
	if h := empty.Hint(); !strings.Contains(h, "no foreign projects") {
		t.Errorf("empty hint: %q", h)
	}
}

func TestIsTargetIdentityErr(t *testing.T) {
	for _, msg := range []string{
		`permission denied: unknown user "dan"`,
		`permission denied: no write grant`,
		`project not found`,
	} {
		if !isTargetIdentityErr(fmt.Errorf("remotedb: %s", msg)) {
			t.Errorf("should match: %q", msg)
		}
	}
	if isTargetIdentityErr(errors.New("connection reset by peer")) {
		t.Error("a transport error is not an identity rejection")
	}
}

// A target whose owner is the caller's own account, in full or by its
// identity prefix, is the bare project name; any other owner is as given.
func TestOwnTarget(t *testing.T) {
	const account = "alice@example.com"
	for _, tc := range []struct{ target, account, want string }{
		{"alice@example.com/team-notes", account, "team-notes"},
		{"alice/team-notes", account, "team-notes"},
		{"team-notes", account, "team-notes"},
		{"bob@example.com/team-notes", account, "bob@example.com/team-notes"},
		{"bob/team-notes", account, "bob/team-notes"},
		{"alic/team-notes", account, "alic/team-notes"}, // not the whole prefix
		{"alice@example.com.evil/team-notes", account, "alice@example.com.evil/team-notes"},
		{"alice/team-notes", "alice", "team-notes"},                          // an account that is a bare name
		{"alice@example.com/team-notes", "", "alice@example.com/team-notes"}, // account unknown: nothing is assumed
		{"alice@example.com/", account, "alice@example.com/"},
		{"", account, ""},
	} {
		if got := OwnTarget(tc.target, tc.account); got != tc.want {
			t.Errorf("OwnTarget(%q, %q) = %q, want %q", tc.target, tc.account, got, tc.want)
		}
	}
}

// The resolver reads the caller's own account as owner without asking
// the remote, in both spellings; a foreign owner resolves as before.
func TestTargetResolverOwnAccountAsOwner(t *testing.T) {
	p := Publisher{Account: "alice@example.com"}
	r := NewTargetResolverFunc(func() ([]string, bool) {
		t.Fatal("a target in the caller's own account must not fetch the listing")
		return nil, false
	})
	r.own = p.OwnTarget
	for _, target := range []string{"alice@example.com/team-notes", "alice/team-notes", "team-notes"} {
		if chk := r.Check(target); chk.Status != TargetOwn {
			t.Errorf("%s: %+v, want own", target, chk)
		}
	}

	r = NewTargetResolverFunc(fixedRefs("bob@example.com/notes"))
	r.own = p.OwnTarget
	if chk := r.Check("bob@example.com/notes"); chk.Status != TargetKnown {
		t.Errorf("a listed foreign ref: %+v", chk)
	}
	if chk := r.Check("bob/notes"); chk.Status != TargetUnknown || chk.Suggestion != "bob@example.com/notes" {
		t.Errorf("an unlisted foreign ref: %+v", chk)
	}
}

// A share to the own-qualified name lands in the same project as the
// bare name, is recorded under it, and conflicts with a share of the
// same facts to either spelling; unshare takes either too.
func TestShareToOwnQualifiedTargetIsTheBareProject(t *testing.T) {
	p, ids := newTestPublisher(t)
	p.Account = "alice@example.com"
	span := []string{string(ids[0])}

	res, err := p.Share(span, "alice@example.com/team-memories")
	if err != nil {
		t.Fatalf("share to the own-qualified name: %v", err)
	}
	if res.Target != "team-memories" || len(res.LedgerEntries) != 1 || res.LedgerEntries[0].Target != "team-memories" {
		t.Errorf("recorded target = %q / %+v, want the bare name", res.Target, res.LedgerEntries)
	}
	in := func(project string) bool {
		var held bool
		p.withLocalDB(func(memDB *db.MemoryDB) {
			facts, _ := memDB.Store.AllByProject(project)
			for _, f := range facts {
				held = held || f.ID == ids[0]
			}
		})
		return held
	}
	if !in("team-memories") || in("alice@example.com/team-memories") {
		t.Errorf("the fact must be in team-memories and under no qualified name")
	}

	for _, again := range []string{"team-memories", "alice/team-memories", "alice@example.com/team-memories"} {
		if _, err := p.Share(span, again); err == nil {
			t.Errorf("a second share to %q must conflict with the first", again)
		}
	}
	if shipped, _, err := p.PreviewShip(mustLoad(t, p, span...), "alice/team-memories"); err != nil || len(shipped) != 1 {
		t.Errorf("preview for the own-qualified name: %v %v", shipped, err)
	}

	if _, err := p.Unshare(span, "alice/team-memories"); err != nil {
		t.Fatalf("unshare by the own-qualified name: %v", err)
	}
	if in("team-memories") {
		t.Error("the fact is still in team-memories after the unshare")
	}

	// A foreign owner still takes the remote route: with no remote
	// configured here, it is refused rather than placed locally.
	if _, err := p.Share(span, "bob@example.com/team-memories"); err == nil || in("bob@example.com/team-memories") {
		t.Errorf("a foreign target must still need the remote, got %v", err)
	}
}
