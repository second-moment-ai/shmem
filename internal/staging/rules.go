package staging

import (
	"fmt"
	"os"
	"path/filepath"
	"time"

	yaml "go.yaml.in/yaml/v4"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

// Rule modes. Draft rules nominate into `shmem memory status`; share
// rules publish without review — loudly (receipt + log), never
// silently.
const (
	ModeDraft = "draft"
	ModeShare = "share"
)

// Rule is one share rule: a natural-language criterion with a mode.
// Targets are project refs: a bare name is a project in your own root;
// owner/name is a co-writable space in someone else's.
type Rule struct {
	Title    string `yaml:"title"`
	Criteria string `yaml:"criteria"`
	Mode     string `yaml:"mode,omitempty"`   // draft (default) | share
	Target   string `yaml:"target,omitempty"` // target project, for share mode (default: settings.default-target)
	// ToolOutput is what a nominated span keeps of each tool call:
	// "collapse" (the default) ships the call line alone, "keep" ships
	// what the tool returned as well, for a rule whose shares are about
	// that output (a bug report quoting a command's exact output).
	ToolOutput string `yaml:"tool-output,omitempty"`
}

// Tool-output values for a rule. Anything but ToolOutputKeep collapses.
const (
	ToolOutputCollapse = "collapse"
	ToolOutputKeep     = "keep"
)

// ProjectRule configures one TARGET project: a default mode for
// nominations aimed at it, optional rules evaluated for it, and
// target-scoped never rules — applied to everything shared INTO the
// project (merged with the global nevers), regardless of where the
// facts came from.
type ProjectRule struct {
	Project string `yaml:"project"`
	Mode    string `yaml:"mode,omitempty"` // draft | share
	Target  string `yaml:"target,omitempty"`
	Rules   []Rule `yaml:"rules,omitempty"`
	// Never lists criteria that must not reach THIS project. A
	// performance-only space can exclude everything unrelated to
	// performance without touching global policy.
	Never []Rule `yaml:"never,omitempty"`
}

// Settings holds tunables.
type Settings struct {
	// StatusWindow is the window `shmem share` status counts recent
	// shares in (e.g. "7d", "48h"). Default 7d.
	StatusWindow string `yaml:"status-window,omitempty"`
	// DefaultTarget is where `memory share` publishes when no --to is
	// given and where share-mode rules without a target: publish.
	// Default "team-memories".
	DefaultTarget string `yaml:"default-target,omitempty"`
}

// RulesConfig is the parsed share-rules.yml.
type RulesConfig struct {
	Settings Settings `yaml:"settings,omitempty"`
	Rules    []Rule   `yaml:"rules,omitempty"`
	// Never lists natural-language criteria for what must NOT be
	// shared. The nominator skips matching moments — or distills them
	// into a version without the protected content and nominates that.
	// Belt, not suspenders: deterministic share filters (.shmemignore
	// redact/substitute/drop) still run at the boundary.
	Never    []Rule        `yaml:"never,omitempty"`
	Projects []ProjectRule `yaml:"projects,omitempty"`
}

// RulesPath is the rules file under root.
func RulesPath(root string) string { return filepath.Join(root, "share-rules.yml") }

// DefaultRulesTemplate seeds the rules file on first use: sensible
// draft-mode rules so reasonable drafts appear out of the box, with the
// share escalation documented but off.
const DefaultRulesTemplate = `# shmem share rules.
#
# Rules watch your captured facts and NOMINATE share-worthy moments
# (see: shmem share). mode: draft nominates only — you decide.
# mode: share publishes without review — loudly (receipt + log entry),
# revocable with one command. Nothing here can share silently.
#
# never: rules say what must NOT be shared. The nominator skips such
# moments, or distills a version without the protected content.
#
# Targets are projects: a bare name is a project in your own root
# (created on first share; grant readers with 'shmem project share'),
# owner/name is a co-writable space in someone else's root.

settings:
  status-window: 7d              # the window status counts recent shares in
  default-target: team-memories  # where shares go when no --to / target: is given

rules:
  - title: milestones
    criteria: something was merged, deployed, released, or a milestone completed
    mode: draft
  - title: decisions
    criteria: decisions with lasting consequences — architecture, dependencies, data formats
    mode: draft
  - title: dead-ends
    criteria: approaches that were tried and abandoned, and why
    mode: draft
  - title: gotchas
    criteria: bugs or gotchas that cost real time to figure out
    mode: draft

never:
  - title: credentials
    criteria: secrets, tokens, API keys, passwords, or connection strings
  - title: personal
    criteria: personal details about individuals, or personnel/HR matters

# Per-project configuration. mode: share auto-shares nominations from
# the project into the target; a per-project never: applies to
# EVERYTHING shared into that project (merged with the global nevers).
#
# projects:
#   - project: my-project
#     mode: share
#     target: team-memories        # or a co-writable space: dan/team-wiki
#     rules:                       # evaluated only against this project
#       - title: benchmarks
#         criteria: benchmark results and the decisions they drove
#         mode: share
#         target: perf-notes       # a rule target pre-aims its nominations
#     never:
#       - title: off-topic
#         criteria: anything unrelated to performance work
`

// LoadRulesConfigFor is LoadRulesConfig for pub's root, with every
// target that names pub's own account as owner read as the bare project
// name (see sharing.OwnTarget). A rules file shared by a team writes a
// space the same way for everyone, its owner included; the owner's scan
// must aim at, dedup against, and apply the never-rules of the same
// project a bare name would.
func LoadRulesConfigFor(pub sharing.Publisher) (RulesConfig, error) {
	cfg, err := LoadRulesConfig(pub.Root)
	return cfg.OwnTargets(pub.OwnTarget), err
}

// OwnTargets returns c with own applied to every target it names: the
// default target, each rule's, and each project entry's name and
// target.
func (c RulesConfig) OwnTargets(own func(string) string) RulesConfig {
	rules := func(in []Rule) []Rule {
		out := append([]Rule(nil), in...)
		for i := range out {
			out[i].Target = own(out[i].Target)
		}
		return out
	}
	c.Settings.DefaultTarget = own(c.Settings.DefaultTarget)
	c.Rules = rules(c.Rules)
	c.Projects = append([]ProjectRule(nil), c.Projects...)
	for i := range c.Projects {
		c.Projects[i].Project = own(c.Projects[i].Project)
		c.Projects[i].Target = own(c.Projects[i].Target)
		c.Projects[i].Rules = rules(c.Projects[i].Rules)
	}
	return c
}

// LoadRulesConfig parses share-rules.yml. A missing file returns an
// empty config, which nominates nothing.
func LoadRulesConfig(root string) (RulesConfig, error) {
	var cfg RulesConfig
	data, err := os.ReadFile(RulesPath(root))
	if err != nil {
		if os.IsNotExist(err) {
			return cfg, nil
		}
		return cfg, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, fmt.Errorf("parse %s: %w", RulesPath(root), err)
	}
	return cfg, nil
}

// EnsureRulesFile writes the template if no rules file exists yet.
func EnsureRulesFile(root string) error {
	if _, err := os.Stat(RulesPath(root)); err == nil {
		return nil
	}
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	return os.WriteFile(RulesPath(root), []byte(DefaultRulesTemplate), 0600)
}

// RulesFor returns the rules the evaluator should apply for a given
// project scope: global rules plus every project-scoped rule whose
// project matches ("" scope = global rules plus all project rules,
// since a scan across projects sees all facts).
func (c RulesConfig) RulesFor(project string) []Rule {
	out := append([]Rule{}, c.Rules...)
	for _, p := range c.Projects {
		if project == "" || p.Project == project {
			out = append(out, p.Rules...)
		}
	}
	return out
}

// routingRules are the rules that can route a nomination from project:
// the globals plus that project's own. A nomination whose facts are all
// in no project is from "default", so a `project: default` block routes
// it like any other project's. Unlike RulesFor, "" here is a moment that
// spans projects (or an item staged before no-project moments were
// named "default"), which only the globals cover. RulesFor("") is every
// rule, which an unscoped scan shows the evaluator, but a project's
// rule must never route facts outside it: its mode: share would carry
// them to its target.
func (c RulesConfig) routingRules(project string) []Rule {
	if project == "" {
		return append([]Rule{}, c.Rules...)
	}
	return c.RulesFor(project)
}

// InertShareProjects names the projects set to mode: share whose setting
// never applies: every rule that reaches their facts sets its own mode,
// and only a rule without one inherits the project's.
func (c RulesConfig) InertShareProjects() []string {
	var out []string
	for _, p := range c.Projects {
		if p.Mode != ModeShare {
			continue
		}
		inert := true
		for _, r := range c.RulesFor(p.Project) {
			if r.Mode != ModeShare && r.Mode != ModeDraft {
				inert = false
				break
			}
		}
		if inert {
			out = append(out, p.Project)
		}
	}
	return out
}

// aimedRulesFor is RulesFor with each rule's Target set to where its
// nominations go (ModeFor), so the evaluator sees a share rule that
// falls back to a default target as aimed there too.
func (c RulesConfig) aimedRulesFor(project string) []Rule {
	var out []Rule
	for _, r := range c.Rules {
		_, r.Target = c.ModeFor(r.Title, project)
		out = append(out, r)
	}
	for _, p := range c.Projects {
		if project == "" || p.Project == project {
			for _, r := range p.Rules {
				_, r.Target = c.ModeFor(r.Title, p.Project)
				out = append(out, r)
			}
		}
	}
	return out
}

// DefaultTarget returns settings.default-target, falling back to
// "team-memories".
func (c RulesConfig) DefaultTarget() string {
	if c.Settings.DefaultTarget != "" {
		return c.Settings.DefaultTarget
	}
	return "team-memories"
}

// ModeFor resolves the effective mode and target for a nomination:
// the matched rule's own mode first, then the project-level default,
// else draft. A share-mode rule with no target of its own shares to
// the default target; a DRAFT rule with a target pre-aims its
// nominations there (shared on approval, no --to needed).
func (c RulesConfig) ModeFor(ruleTitle, project string) (mode, target string) {
	// Match by title only within the rules that could have produced
	// this nomination: the globals plus the nomination's OWN project's
	// rules. Cross-project scans feed the evaluator every project's
	// rules, so an unscoped title match would let project B's share-
	// mode rule auto-share project A's facts just because both named a
	// rule "benchmarks".
	ruleTarget := ""
	for _, r := range c.routingRules(project) {
		if r.Title == ruleTitle {
			switch r.Mode {
			case ModeShare:
				if r.Target != "" {
					return ModeShare, r.Target
				}
				return ModeShare, c.DefaultTarget()
			case ModeDraft:
				// Explicit draft pins review even under a project share
				// default — but the rule's target still aims it.
				return ModeDraft, r.Target
			}
			// Unset (or unrecognized) mode: the rule states no mode of its
			// own, so the MODE falls through to the project default below.
			// But a target: it set is more specific than any project/global
			// default and must survive the fallthrough — otherwise a rule
			// with a target but no explicit mode is pre-aimed nowhere.
			ruleTarget = r.Target
			break
		}
	}
	if project != "" {
		for _, p := range c.Projects {
			if p.Project == project && p.Mode == ModeShare {
				if ruleTarget != "" {
					return ModeShare, ruleTarget
				}
				if p.Target != "" {
					return ModeShare, p.Target
				}
				return ModeShare, c.DefaultTarget()
			}
		}
	}
	return ModeDraft, ruleTarget
}

// RuleTarget is one target the rules file aims at, and where it is
// spelled — the unit `share rules` validates.
type RuleTarget struct {
	Where  string // e.g. `rule "benchmarks"`, `project "my-project"`
	Target string
}

// Targets enumerates every target the config names: the default target,
// rule targets, and per-project targets (including project-scoped
// rules' own).
func (c RulesConfig) Targets() []RuleTarget {
	var out []RuleTarget
	if c.Settings.DefaultTarget != "" {
		out = append(out, RuleTarget{Where: "settings.default-target", Target: c.Settings.DefaultTarget})
	}
	for _, r := range c.Rules {
		if r.Target != "" {
			out = append(out, RuleTarget{Where: fmt.Sprintf("rule %q", r.Title), Target: r.Target})
		}
	}
	for _, p := range c.Projects {
		if p.Target != "" {
			out = append(out, RuleTarget{Where: fmt.Sprintf("project %q", p.Project), Target: p.Target})
		}
		for _, r := range p.Rules {
			if r.Target != "" {
				out = append(out, RuleTarget{Where: fmt.Sprintf("rule %q (project %q)", r.Title, p.Project), Target: r.Target})
			}
		}
	}
	return out
}

// NeverFor returns the never-criteria protecting a TARGET project: the
// global nevers plus the target's own. These ride into distillations as
// strict omissions and into the evaluator as skip criteria.
func (c RulesConfig) NeverFor(target string) []Rule {
	out := append([]Rule{}, c.Never...)
	for _, p := range c.Projects {
		if p.Project == target {
			out = append(out, p.Never...)
		}
	}
	return out
}

// Warnings are what the rules say that can never take effect, for the
// tools that save or show them. A `project: default` block's never
// list protects shares into the default project, which can't receive
// any.
func (c RulesConfig) Warnings() []string {
	var out []string
	for _, p := range c.Projects {
		if projects.IsDefault(p.Project) && len(p.Never) > 0 {
			out = append(out, fmt.Sprintf("project %q: never rules protect what is shared into a project, and nothing can be shared into %q, so they never apply; put them in the top-level never list to cover every share", p.Project, projects.DefaultProject))
		}
	}
	return out
}

// StatusWindow parses settings.status-window ("7d", "48h", "90m"),
// defaulting to 7 days.
func (c RulesConfig) StatusWindow() time.Duration {
	s := c.Settings.StatusWindow
	if s == "" {
		return 7 * 24 * time.Hour
	}
	if d, err := time.ParseDuration(s); err == nil {
		return d
	}
	// day/week suffixes time.ParseDuration rejects
	var n int
	if len(s) >= 2 {
		if _, err := fmt.Sscanf(s[:len(s)-1], "%d", &n); err == nil && n > 0 {
			switch s[len(s)-1] {
			case 'd':
				return time.Duration(n) * 24 * time.Hour
			case 'w':
				return time.Duration(n) * 7 * 24 * time.Hour
			}
		}
	}
	return 7 * 24 * time.Hour
}

// CollapseTools reports whether a nomination under ruleTitle, from
// project, ships its tool calls without their output: true unless that
// rule sets tool-output: keep. The rule is matched as ModeFor matches
// it; a title no rule has (a rule since renamed) collapses.
func (c RulesConfig) CollapseTools(ruleTitle, project string) bool {
	for _, r := range c.routingRules(project) {
		if r.Title == ruleTitle {
			return r.ToolOutput != ToolOutputKeep
		}
	}
	return true
}

func (c RulesConfig) allRules() []Rule {
	out := append([]Rule{}, c.Rules...)
	for _, p := range c.Projects {
		out = append(out, p.Rules...)
	}
	return out
}
