package staging

import (
	"github.com/second-moment-ai/shmem/internal/shares"
	"os"
	"strings"
	"testing"
	"time"
)

func writeRules(t *testing.T, root, content string) {
	t.Helper()
	if err := os.WriteFile(RulesPath(root), []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestLoadRulesConfigYAML(t *testing.T) {
	root := t.TempDir()
	writeRules(t, root, `
settings:
  status-window: 48h
rules:
  - title: gotchas
    criteria: bugs that cost real time
    mode: share
    target: dan/demo-team
  - title: decisions
    criteria: decisions with lasting consequences
projects:
  - project: shmem-perf
    mode: share
    target: dan/demo-team
    rules:
      - title: benchmarks
        criteria: benchmark results and their decisions
        mode: share
        target: dan/demo-team
`)
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StatusWindow() != 48*time.Hour {
		t.Errorf("window: %v", cfg.StatusWindow())
	}
	if len(cfg.Rules) != 2 || cfg.Rules[0].Title != "gotchas" || cfg.Rules[0].Mode != ModeShare || cfg.Rules[0].Target != "dan/demo-team" {
		t.Errorf("rules: %+v", cfg.Rules)
	}
	if cfg.Rules[1].Mode != "" {
		t.Errorf("unmarked rule should have empty mode: %+v", cfg.Rules[1])
	}
	if len(cfg.Projects) != 1 || len(cfg.Projects[0].Rules) != 1 {
		t.Fatalf("projects: %+v", cfg.Projects)
	}

	// Project-scoped rules only apply to their project's scans.
	if got := cfg.RulesFor("shmem-perf"); len(got) != 3 {
		t.Errorf("RulesFor(shmem-perf): %d rules", len(got))
	}
	if got := cfg.RulesFor("other"); len(got) != 2 {
		t.Errorf("RulesFor(other): %d rules", len(got))
	}
	if got := cfg.RulesFor(""); len(got) != 3 {
		t.Errorf("RulesFor(''): %d rules", len(got))
	}

}

func TestModeFor(t *testing.T) {
	cfg := RulesConfig{
		Rules: []Rule{
			{Title: "gotchas", Criteria: "c", Mode: ModeShare, Target: "g/auto"},
			{Title: "decisions", Criteria: "c", Mode: ModeDraft},
			{Title: "plain", Criteria: "c"},
		},
		Projects: []ProjectRule{{Project: "proj", Mode: ModeShare, Target: "g/proj"}},
	}

	if mode, target := cfg.ModeFor("gotchas", ""); mode != ModeShare || target != "g/auto" {
		t.Errorf("share rule: %s %s", mode, target)
	}
	// Explicit draft pins review even under a project share default.
	if mode, _ := cfg.ModeFor("decisions", "proj"); mode != ModeDraft {
		t.Errorf("draft pin must beat project default: %s", mode)
	}
	// A draft rule's target pre-aims its nominations.
	aimed := RulesConfig{Rules: []Rule{{Title: "perf", Criteria: "c", Mode: ModeDraft, Target: "perf-notes"}}}
	if mode, target := aimed.ModeFor("perf", ""); mode != ModeDraft || target != "perf-notes" {
		t.Errorf("draft pre-aim: %s %s", mode, target)
	}
	// A rule with a target: but NO explicit mode still pre-aims there —
	// the target must survive the fall-through to the (draft) default,
	// not be dropped to "".
	untyped := RulesConfig{Rules: []Rule{{Title: "perf", Criteria: "c", Target: "perf-notes"}}}
	if mode, target := untyped.ModeFor("perf", ""); mode != ModeDraft || target != "perf-notes" {
		t.Errorf("unset-mode rule must keep its target: %s %s", mode, target)
	}
	// Under a project share default, an unset-mode rule inherits share
	// but its own target still wins over the project's target.
	overProj := RulesConfig{
		Projects: []ProjectRule{{Project: "proj", Mode: ModeShare, Target: "g/proj"}},
		Rules:    []Rule{{Title: "perf", Criteria: "c", Target: "perf-notes"}},
	}
	if mode, target := overProj.ModeFor("perf", "proj"); mode != ModeShare || target != "perf-notes" {
		t.Errorf("rule target must win over project target: %s %s", mode, target)
	}
	// Unmarked rule inherits the project default.
	if mode, target := cfg.ModeFor("plain", "proj"); mode != ModeShare || target != "g/proj" {
		t.Errorf("project default: %s %s", mode, target)
	}
	// A title the config doesn't name inherits the project default too.
	if mode, target := cfg.ModeFor("unnamed", "proj"); mode != ModeShare || target != "g/proj" {
		t.Errorf("default rule under project share: %s %s", mode, target)
	}
	if mode, _ := cfg.ModeFor("plain", "other"); mode != ModeDraft {
		t.Errorf("no default elsewhere: %s", mode)
	}

	// Share-mode entries without a target fall back to the default target.
	fallback := RulesConfig{
		Settings: Settings{DefaultTarget: "notes"},
		Rules:    []Rule{{Title: "bare-share", Criteria: "c", Mode: ModeShare}},
		Projects: []ProjectRule{{Project: "p2", Mode: ModeShare}},
	}
	if mode, target := fallback.ModeFor("bare-share", ""); mode != ModeShare || target != "notes" {
		t.Errorf("rule default-target fallback: %s %s", mode, target)
	}
	if mode, target := fallback.ModeFor("unnamed", "p2"); mode != ModeShare || target != "notes" {
		t.Errorf("project default-target fallback: %s %s", mode, target)
	}
	if (RulesConfig{}).DefaultTarget() != "team-memories" {
		t.Error("built-in default target must be team-memories")
	}
}

func TestDefaultTemplateParses(t *testing.T) {
	root := t.TempDir()
	if err := EnsureRulesFile(root); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Rules) != 4 {
		t.Errorf("template rules: %d", len(cfg.Rules))
	}
	for _, r := range cfg.Rules {
		if r.Mode == ModeShare {
			t.Errorf("template must not auto-share by default: %+v", r)
		}
	}
	if cfg.StatusWindow() != 7*24*time.Hour {
		t.Errorf("template window: %v", cfg.StatusWindow())
	}
}

func TestStatusWindowParsing(t *testing.T) {
	cases := map[string]time.Duration{
		"":    7 * 24 * time.Hour,
		"48h": 48 * time.Hour,
		"3d":  72 * time.Hour,
		"1w":  7 * 24 * time.Hour,
		"bad": 7 * 24 * time.Hour,
	}
	for in, want := range cases {
		cfg := RulesConfig{Settings: Settings{StatusWindow: in}}
		if got := cfg.StatusWindow(); got != want {
			t.Errorf("window(%q) = %v, want %v", in, got, want)
		}
	}
}

func TestNeverForMergesTargetScoped(t *testing.T) {
	cfg := RulesConfig{
		Never: []Rule{{Title: "credentials", Criteria: "secrets"}},
		Projects: []ProjectRule{
			{Project: "perf-notes", Never: []Rule{{Title: "off-topic", Criteria: "anything unrelated to performance"}}},
			{Project: "other", Never: []Rule{{Title: "x", Criteria: "y"}}},
		},
	}
	if got := cfg.NeverFor("perf-notes"); len(got) != 2 {
		t.Errorf("NeverFor(perf-notes): %d rules, want global+target = 2", len(got))
	}
	if got := cfg.NeverFor("elsewhere"); len(got) != 1 {
		t.Errorf("NeverFor(elsewhere): %d rules, want just global = 1", len(got))
	}
}

func TestTargetsEnumeratesEveryAim(t *testing.T) {
	cfg := RulesConfig{
		Settings: Settings{DefaultTarget: "team-memories"},
		Rules: []Rule{
			{Title: "perf", Target: "dan/shmem-team"},
			{Title: "untargeted"},
		},
		Projects: []ProjectRule{
			{Project: "proj", Target: "eve/notes", Rules: []Rule{
				{Title: "scoped", Target: "dan/perf"},
			}},
		},
	}
	got := cfg.Targets()
	want := map[string]string{
		"settings.default-target":        "team-memories",
		`rule "perf"`:                    "dan/shmem-team",
		`project "proj"`:                 "eve/notes",
		`rule "scoped" (project "proj")`: "dan/perf",
	}
	if len(got) != len(want) {
		t.Fatalf("Targets() = %+v, want %d entries", got, len(want))
	}
	for _, rt := range got {
		if want[rt.Where] != rt.Target {
			t.Errorf("Targets() entry %q → %q, want %q", rt.Where, rt.Target, want[rt.Where])
		}
	}
}

func TestImportDiscardsOverridesAStagedSpan(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{Title: "staged here", SourceIDs: []string{"a", "b"}})
	ib.Close()
	n, err := ImportDiscards(root, []Item{{Title: "turned down there", SourceIDs: []string{"b", "a"}}})
	if err != nil || n != 1 {
		t.Fatalf("import = %d, %v", n, err)
	}
	ib, _ = Open(root)
	defer ib.Close()
	if staged, _ := ib.List(StatusStaged); len(staged) != 0 {
		t.Fatalf("still staged: %+v; the user's no should apply", staged)
	}
}

func TestSettleSharedSettlesAStagedSpan(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-span", Title: "shared there", SourceIDs: []string{"a", "b"}})
	ib.Add(Item{ID: "n-dist", Title: "distilled there", SourceIDs: []string{"c"}})
	ib.Add(Item{ID: "n-else", Title: "aimed elsewhere", SourceIDs: []string{"d"}, Target: "other"})
	ib.Add(Item{ID: "n-unaimed", Title: "shared to a non-default space", SourceIDs: []string{"e"}})
	ib.Close()
	team := RulesConfig{}.DefaultTarget()
	entries := []shares.Entry{
		{Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "a", Target: team, SourceIDs: []string{"b", "a"}},
		{Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "m1", Target: team, SourceIDs: []string{"c"}},
		{Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "d", Target: team, SourceIDs: []string{"d"}},
		{Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "e", Target: "notes", SourceIDs: []string{"e"}},
	}
	if n, err := SettleShared(root, entries); err != nil || n != 2 {
		t.Fatalf("SettleShared = %d, %v; want 2", n, err)
	}
	ib, _ = Open(root)
	defer ib.Close()
	for id, want := range map[string][2]string{"n-span": {"", "a"}, "n-dist": {"m1", "m1"}} {
		if it, _ := ib.Get(id); it.Status != StatusShared || it.DistilledID != want[0] || it.PlacedID != want[1] {
			t.Errorf("%s = %s, distilled %q, placed %q; want shared, %q, %q", id, it.Status, it.DistilledID, it.PlacedID, want[0], want[1])
		}
	}
	if it, _ := ib.Get("n-else"); it.Status != StatusStaged {
		t.Errorf("n-else = %s; a nomination aimed elsewhere stays staged", it.Status)
	}
	if it, _ := ib.Get("n-unaimed"); it.Status != StatusStaged {
		t.Errorf("n-unaimed = %s; an unaimed nomination stays staged when the share went to another space", it.Status)
	}
}

// Nothing can be shared into the default project, so rules aimed there
// are refused when written, wherever the file names the target.
func TestParseRulesRefusesDefaultTarget(t *testing.T) {
	for _, doc := range []string{
		"settings:\n  default-target: default\n",
		"rules:\n  - title: g\n    criteria: c\n    target: default\n",
		"projects:\n  - project: alpha\n    mode: share\n    target: default\n",
		"projects:\n  - project: alpha\n    rules:\n      - title: g\n        criteria: c\n        target: default\n",
	} {
		_, err := ParseRules([]byte(doc))
		if err == nil || !strings.Contains(err.Error(), `cannot share to "default"`) {
			t.Errorf("ParseRules(%q) = %v, want the default-target refusal", doc, err)
		}
	}
	if _, err := ParseRules([]byte("projects:\n  - project: default\n    mode: share\n    target: team\n")); err != nil {
		t.Errorf("a default block aimed at a named project was refused: %v", err)
	}
}

// A default block's never list protects shares into the default
// project, which can't receive any, so it is flagged as inert.
func TestRulesWarnOnDefaultBlockNever(t *testing.T) {
	cfg, err := ParseRules([]byte("projects:\n  - project: default\n    never:\n      - title: n\n        criteria: c\n  - project: alpha\n    never:\n      - title: n\n        criteria: c\n"))
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.Warnings()
	if len(w) != 1 || !strings.Contains(w[0], `project "default": never rules`) {
		t.Errorf("Warnings = %q, want one for the default block only", w)
	}
}

// ModeFor routes a no-project nomination, named "default", by the
// default block, and leaves a cross-project one ("") to the globals.
func TestModeForDefaultBlock(t *testing.T) {
	cfg, err := ParseRules([]byte("rules:\n  - title: g\n    criteria: c\nprojects:\n  - project: default\n    mode: share\n    target: team\n"))
	if err != nil {
		t.Fatal(err)
	}
	if mode, target := cfg.ModeFor("g", "default"); mode != ModeShare || target != "team" {
		t.Errorf("ModeFor(g, default) = %s %q, want share team", mode, target)
	}
	if mode, target := cfg.ModeFor("g", ""); mode != ModeDraft || target != "" {
		t.Errorf("ModeFor(g, \"\") = %s %q, want draft with no target", mode, target)
	}
}
