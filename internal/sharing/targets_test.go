package sharing

import (
	"errors"
	"fmt"
	"strings"
	"testing"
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
