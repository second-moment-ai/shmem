package cli

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// A rules file written for a whole team names the team's space with its
// owner, including for the owner. `shmem share rules` must not tell the
// owner that the remote doesn't know their own project.
func TestUnknownRuleTargetsOwnAccount(t *testing.T) {
	cfg, err := staging.ParseRules([]byte(`settings:
  default-target: alice@example.com/team-notes
rules:
  - title: own-full
    criteria: anything
    target: alice@example.com/team-notes
  - title: own-prefix
    criteria: anything
    target: alice/team-notes
  - title: foreign-known
    criteria: anything
    target: bob@example.com/shared
  - title: foreign-unknown
    criteria: anything
    target: carol@example.com/nowhere
`))
	if err != nil {
		t.Fatal(err)
	}
	fetches := 0
	resolver := sharing.NewTargetResolverFunc(func() ([]string, bool) {
		fetches++
		return []string{"bob@example.com/shared"}, true
	})
	own := func(target string) string { return sharing.OwnTarget(target, "alice@example.com") }

	got := unknownRuleTargets(cfg, resolver, own)
	if len(got) != 1 || !strings.Contains(got[0], `"carol@example.com/nowhere"`) {
		t.Fatalf("want one warning, for carol@example.com/nowhere; got %q", got)
	}
	if fetches != 1 {
		t.Errorf("listing fetched %d times, want 1", fetches)
	}

	// Without the own-account reading, the owner's own targets are
	// checked against a listing that can never hold them.
	asGiven := func(target string) string { return target }
	if n := len(unknownRuleTargets(cfg, sharing.NewTargetResolverFunc(func() ([]string, bool) {
		return []string{"bob@example.com/shared"}, true
	}), asGiven)); n < 3 {
		t.Errorf("as-given reading warned %d times; the fixture no longer exercises own targets", n)
	}
}
