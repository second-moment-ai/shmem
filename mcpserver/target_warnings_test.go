package mcpserver

import (
	"strings"
	"testing"

	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

func stubTargetResolver(t *testing.T, refs []string, ok bool) {
	t.Helper()
	orig := newTargetResolver
	newTargetResolver = func() *sharing.TargetResolver {
		return sharing.NewTargetResolverFunc(func() ([]string, bool) { return refs, ok })
	}
	t.Cleanup(func() { newTargetResolver = orig })
}

func TestTargetWarningsFlagsUnknownAimsAndRuleTargets(t *testing.T) {
	stubTargetResolver(t, []string{"dan@secondmoment.ai/shmem-team"}, true)
	pending := []staging.Item{
		{ID: "n-11111111", Target: "dan/shmem-team"},                 // unknown, suggestible
		{ID: "n-22222222", Target: "team-memories"},                  // own: fine
		{ID: "n-33333333", Target: "dan@secondmoment.ai/shmem-team"}, // known: fine
		{ID: "n-44444444"}, // unaimed: fine
	}
	cfg := staging.RulesConfig{
		Rules: []staging.Rule{{Title: "perf", Target: "bob/notes"}},
	}
	warnings := targetWarnings(sharing.Publisher{}, pending, cfg)
	if len(warnings) != 2 {
		t.Fatalf("warnings: %v", warnings)
	}
	if !strings.Contains(warnings[0], "n-11111111") ||
		!strings.Contains(warnings[0], `did you mean "dan@secondmoment.ai/shmem-team"?`) {
		t.Errorf("nomination warning must name the item and suggest the spelling: %q", warnings[0])
	}
	if !strings.Contains(warnings[1], `rule "perf"`) || !strings.Contains(warnings[1], `"bob/notes"`) {
		t.Errorf("rule warning must name the rule and target: %q", warnings[1])
	}
}

func TestTargetWarningsDedupes(t *testing.T) {
	stubTargetResolver(t, []string{}, true)
	// The same rule aimed two nominations: the identical staged aim
	// still warns per nomination (each needs its own re-aim), but the
	// rule itself warns once.
	cfg := staging.RulesConfig{
		Rules: []staging.Rule{
			{Title: "perf", Target: "dan/x"},
			{Title: "perf2", Target: "dan/x"},
		},
	}
	warnings := targetWarnings(sharing.Publisher{}, nil, cfg)
	if len(warnings) != 2 {
		t.Fatalf("distinct rules warn separately: %v", warnings)
	}
}

func TestTargetWarningsSilentWhenUnverifiable(t *testing.T) {
	stubTargetResolver(t, nil, false)
	pending := []staging.Item{{ID: "n-11111111", Target: "dan/shmem-team"}}
	cfg := staging.RulesConfig{Rules: []staging.Rule{{Title: "perf", Target: "bob/notes"}}}
	if warnings := targetWarnings(sharing.Publisher{}, pending, cfg); len(warnings) != 0 {
		t.Errorf("unverifiable listing must not warn: %v", warnings)
	}
}

// A target whose owner is the caller's own account is the bare project:
// neither a rule, the default target nor a staged aim written that way
// warns, in either spelling, while a foreign owner still does.
func TestTargetWarningsOwnAccountAsOwner(t *testing.T) {
	stubTargetResolver(t, []string{}, true)
	pub := sharing.Publisher{Account: "alice@example.com"}
	pending := []staging.Item{
		{ID: "n-11111111", Target: "alice@example.com/team-notes"},
		{ID: "n-22222222", Target: "alice/team-notes"},
	}
	cfg := staging.RulesConfig{
		Settings: staging.Settings{DefaultTarget: "alice@example.com/team-notes"},
		Rules: []staging.Rule{
			{Title: "full", Target: "alice@example.com/team-notes"},
			{Title: "prefix", Target: "alice/team-notes"},
		},
	}
	if warnings := targetWarnings(pub, pending, cfg); len(warnings) != 0 {
		t.Errorf("own-qualified targets must not warn: %v", warnings)
	}

	cfg.Rules = append(cfg.Rules, staging.Rule{Title: "theirs", Target: "bob@example.com/team-notes"})
	warnings := targetWarnings(pub, pending, cfg)
	if len(warnings) != 1 || !strings.Contains(warnings[0], `rule "theirs"`) {
		t.Errorf("a foreign owner must still warn, and only it: %v", warnings)
	}
}
