package staging

import (
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharing"
)

// A rule aimed at a project of the caller's own account, written with
// the account as owner, is the rule aimed at the bare name: the scan
// aims its nominations there and warns about nothing, in either
// spelling of the owner, without asking the remote.
func TestScanOwnQualifiedTargetIsAimed(t *testing.T) {
	for _, target := range []string{"alice@example.com/team-notes", "alice/team-notes"} {
		t.Run(target, func(t *testing.T) {
			root, dbPath := scanEnv(t)
			seedScanFacts(t, dbPath, "proj", 3)
			writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: draft\n    target: "+target+"\n")
			stubResolver(t, []string{}, true) // the remote lists nothing: only an own target passes

			pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "alice", ActorAgent: "test", Account: "alice@example.com"}
			l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
			res, err := ScanWith(pub, l, time.Now().Add(-2*time.Hour), "")
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Warnings) != 0 {
				t.Errorf("an own-qualified target must not warn: %v", res.Warnings)
			}
			if len(res.Nominations) != 1 || res.Nominations[0].Target != "team-notes" {
				t.Fatalf("the nomination must be aimed at the bare name: %+v", res.Nominations)
			}
			if pending := stagedItems(t, root); len(pending) != 1 || pending[0].Target != "team-notes" || pending[0].Note != "" {
				t.Errorf("staged item: %+v", pending)
			}
		})
	}
}

// The same moment is not nominated twice because the rules file changed
// how it spells the target: bare, then own-qualified, then by prefix.
func TestScanOwnQualifiedTargetDedupsAgainstBare(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	stubResolver(t, []string{}, true)
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "alice", ActorAgent: "test", Account: "alice@example.com"}
	l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
	since := time.Now().Add(-2 * time.Hour)

	for i, target := range []string{"team-notes", "alice@example.com/team-notes", "alice/team-notes"} {
		writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: draft\n    target: "+target+"\n")
		res, err := ScanWith(pub, l, since, "")
		if err != nil {
			t.Fatal(err)
		}
		if i > 0 && len(res.Nominations) != 0 {
			t.Errorf("rule aimed at %q nominated the moment again: %+v", target, res.Nominations)
		}
		if pending := stagedItems(t, root); len(pending) != 1 || pending[0].Target != "team-notes" {
			t.Fatalf("after the rule aimed at %q: %+v", target, pending)
		}
	}
}

// A foreign owner is still someone else's project: unknown to the
// remote, its nomination is staged unaimed with a warning, as before.
func TestScanForeignQualifiedTargetUnchanged(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: draft\n    target: bob@example.com/team-notes\n")
	stubResolver(t, []string{}, true)

	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "alice", ActorAgent: "test", Account: "alice@example.com"}
	l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
	res, err := ScanWith(pub, l, time.Now().Add(-2*time.Hour), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Target != "" || len(res.Warnings) != 1 {
		t.Fatalf("a foreign unknown target must nominate unaimed with a warning: %+v", res)
	}
}

func TestRulesConfigOwnTargets(t *testing.T) {
	own := func(s string) string { return sharing.OwnTarget(s, "alice@example.com") }
	cfg := RulesConfig{
		Settings: Settings{DefaultTarget: "alice@example.com/team-notes"},
		Rules:    []Rule{{Title: "a", Target: "alice/team-notes"}, {Title: "b", Target: "bob/notes"}, {Title: "c"}},
		Projects: []ProjectRule{{Project: "alice/proj", Target: "alice@example.com/other", Rules: []Rule{{Title: "d", Target: "alice/x"}}}},
	}
	got := cfg.OwnTargets(own)
	if got.Settings.DefaultTarget != "team-notes" || got.Rules[0].Target != "team-notes" ||
		got.Rules[1].Target != "bob/notes" || got.Rules[2].Target != "" {
		t.Errorf("top-level targets: %+v", got)
	}
	if p := got.Projects[0]; p.Project != "proj" || p.Target != "other" || p.Rules[0].Target != "x" {
		t.Errorf("project block: %+v", p)
	}
	if cfg.Rules[0].Target != "alice/team-notes" || cfg.Projects[0].Rules[0].Target != "alice/x" {
		t.Errorf("OwnTargets must not change the config it was called on: %+v", cfg)
	}
}
