// Package sharestatus computes the sharing summary behind `shmem share
// status` and the share_status agent tool: one block per space the user
// shares into (who can read it, the rules aimed at it, the never rules
// protecting it, and how much has been shared there), plus the
// nominations awaiting review. The history itself stays in `share log`;
// status only counts it.
package sharestatus

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"time"

	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

// Summary is the whole status view.
type Summary struct {
	Spaces      []Space        `json:"spaces"`
	Nominations []staging.Item `json:"nominations"`
	// AutoShared lists the nominations share-mode rules published inside
	// the window, newest first.
	AutoShared []staging.Item `json:"auto_shared,omitempty"`
	// Window bounds each space's Recent count: settings.status-window,
	// 7d by default.
	Window       string            `json:"window"`
	AutoProjects map[string]string `json:"auto_projects,omitempty"`
	LastScan     time.Time         `json:"last_scan,omitempty"`
	// Replay is a history replay still under way (shmem share scan --since).
	Replay *staging.ReplayState `json:"replay,omitempty"`
	// ReplayModeUnknown is set by a reader of another server's summary
	// whose replay didn't say whether it auto-shares: a server from
	// before replays could only nominate, which shares what a
	// share-mode rule matches.
	ReplayModeUnknown bool `json:"-"`
	// Unreadable counts facts scans skipped because the model's answer
	// could not be read; UnreadableAt is the latest skip.
	Unreadable   int       `json:"unreadable,omitempty"`
	UnreadableAt time.Time `json:"unreadable_at,omitempty"`
	// ScansStopped: scans skipped as many unreadable windows in a row
	// as they will, and now stop at the next one.
	ScansStopped bool `json:"scans_stopped,omitempty"`
}

// Space is one target the user shares into.
type Space struct {
	Target string   `json:"target"`
	People []Person `json:"people"`
	// RosterComplete reports whether People lists everyone who can read
	// the space. False when the roster could not be fetched (no server,
	// or it didn't answer): People then holds only you and whoever has
	// shared into the space.
	RosterComplete bool   `json:"roster_complete"`
	Rules          []Rule `json:"rules,omitempty"`
	// Never lists the titles of the never rules protecting the space:
	// the global ones plus the space's own.
	Never []string `json:"never,omitempty"`
	// Shared counts share acts still standing (a span counts once);
	// SharedFacts counts the facts they placed. Retracted counts the
	// ones later unshared. Recent is the standing shares inside the
	// window; First is the oldest standing share.
	Shared      int       `json:"shared"`
	SharedFacts int       `json:"shared_facts"`
	Retracted   int       `json:"retracted"`
	Recent      int       `json:"recent"`
	First       time.Time `json:"first_share,omitempty"`
}

// Person is someone who can read a space or has shared into it.
type Person struct {
	ID  string `json:"id"`
	You bool   `json:"you,omitempty"`
	// Reader is true when the person can read the space: its owner, or
	// a member of a group granted access. Meaningful only when the
	// space's roster is complete.
	Reader bool `json:"reader"`
	Shared int  `json:"shared"`
}

// Rule is one rule aimed at a space. Project is set for a rule scoped
// to a source project, and for a project-level share default (then
// Title is empty: everything nominated from Project shares).
type Rule struct {
	Title    string `json:"title,omitempty"`
	Criteria string `json:"criteria,omitempty"`
	Mode     string `json:"mode"` // share | draft
	Project  string `json:"project,omitempty"`
}

// ServerRoster, RosterConn and NewRosterConn live in sharing, where a
// scan's share check reaches them too.
type (
	ServerRoster = sharing.ServerRoster
	RosterConn   = sharing.RosterConn
)

var NewRosterConn = sharing.NewRosterConn

// Roster answers who can read a space.
type Roster interface {
	// Readers lists the identities that can read target, ok=false when
	// that can't be determined.
	Readers(target string) (readers []string, ok bool)
}

// Input is everything Compute needs, gathered by Load (or a test).
type Input struct {
	Config     staging.RulesConfig
	Pending    []staging.Item
	AutoShared []staging.Item
	Log        []sharing.LogEntry
	// Granted lists own projects carrying a group grant.
	Granted []string
	// You lists the spellings of the current user: the author stamp and
	// the account identity.
	You      []string
	Roster   Roster
	Now      time.Time
	LastScan time.Time
	Replay   *staging.ReplayState
	// Unreadable and UnreadableAt are the scans' skip record.
	Unreadable   int
	UnreadableAt time.Time
	ScansStopped bool
}

// LoadFor gathers the Input from the workspace pub names and computes the
// summary, with you as the current user's spellings and roster answering
// who reads each space.
func LoadFor(pub sharing.Publisher, you []string, roster Roster) (Summary, error) {
	root := pub.Root
	if err := staging.EnsureRulesFile(root); err != nil {
		return Summary{}, err
	}
	cfg, _ := staging.LoadRulesConfigFor(pub)
	ib, err := staging.Open(root)
	if err != nil {
		return Summary{}, err
	}
	pending, _ := ib.List(staging.StatusStaged)
	autoShared, _ := ib.List(staging.StatusAutoShared)
	ib.Close()
	// One space per project, however an item's target spells its owner.
	for _, items := range [][]staging.Item{pending, autoShared} {
		for i := range items {
			items[i].Target = pub.OwnTarget(items[i].Target)
			if items[i].TargetOverride != "" {
				items[i].TargetOverride = pub.OwnTarget(items[i].TargetOverride)
			}
		}
	}

	log, err := pub.ShareLog("", time.Time{}, false)
	if err != nil {
		return Summary{}, err
	}
	unreadable, unreadableAt := staging.Unreadable(root)
	return Compute(Input{
		Config: cfg, Pending: pending, AutoShared: autoShared, Log: log, Granted: grantedProjects(filepath.Join(root, "projects")),
		You: you, Roster: roster, Now: time.Now(), LastScan: staging.LastEval(root), Replay: staging.Replay(root),
		Unreadable: unreadable, UnreadableAt: unreadableAt, ScansStopped: staging.ScansStopped(root),
	}), nil
}

// grantedProjects lists own projects carrying at least one group grant,
// from the permissions files under projectsRoot (on a client, the local
// mirror).
func grantedProjects(projectsRoot string) []string {
	entries, err := os.ReadDir(projectsRoot)
	if err != nil {
		return nil
	}
	var out []string
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pp, err := permissions.LoadProjectPermissions(filepath.Join(projectsRoot, entry.Name()))
		if err != nil || pp == nil || len(pp.Grants) == 0 {
			continue
		}
		out = append(out, entry.Name())
	}
	return out
}

// Compute builds the summary from its inputs. Pure apart from the
// roster lookups.
func Compute(in Input) Summary {
	cfg := in.Config
	window := cfg.StatusWindow()
	isYou := map[string]bool{}
	for _, y := range in.You {
		isYou[y] = true
	}

	spaces := map[string]*Space{}
	space := func(target string) *Space {
		if s, ok := spaces[target]; ok {
			return s
		}
		s := &Space{Target: target}
		spaces[target] = s
		return s
	}

	// The default target always has a block: it's where manual shares
	// and unaimed nominations go.
	defaultTarget := cfg.DefaultTarget()
	space(defaultTarget)
	for _, r := range cfg.Rules {
		mode, target := cfg.ModeFor(r.Title, "")
		if target == "" {
			target = defaultTarget
		}
		s := space(target)
		s.Rules = append(s.Rules, Rule{Title: r.Title, Criteria: r.Criteria, Mode: mode})
	}
	for _, p := range cfg.Projects {
		for _, r := range p.Rules {
			mode, target := cfg.ModeFor(r.Title, p.Project)
			if target == "" {
				target = defaultTarget
			}
			s := space(target)
			s.Rules = append(s.Rules, Rule{Title: r.Title, Criteria: r.Criteria, Mode: mode, Project: p.Project})
		}
		if p.Mode == staging.ModeShare {
			target := p.Target
			if target == "" {
				target = defaultTarget
			}
			s := space(target)
			s.Rules = append(s.Rules, Rule{Mode: staging.ModeShare, Project: p.Project})
		}
	}
	for _, g := range in.Granted {
		space(g)
	}
	for _, it := range in.Pending {
		if aim := it.Aim(); aim != "" {
			space(aim)
		}
	}
	// A space you have shared into is one you share with, rule or not.
	// Spaces only others share into are ones you read, not share with.
	for _, e := range in.Log {
		if e.Event == "share" && isYou[e.Person] && e.Target != "" {
			space(e.Target)
		}
	}

	byTarget := map[string][]sharing.LogEntry{}
	for _, e := range in.Log {
		byTarget[e.Target] = append(byTarget[e.Target], e)
	}

	var out []Space
	for target, s := range spaces {
		s.Never = neverTitles(cfg.NeverFor(target))
		var readers []string
		if in.Roster != nil {
			readers, s.RosterComplete = in.Roster.Readers(target)
		}
		s.People = tally(s, byTarget[target], readers, isYou, in.You, in.Now.Add(-window))
		out = append(out, *s)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Target == defaultTarget) != (out[j].Target == defaultTarget) {
			return out[i].Target == defaultTarget
		}
		return out[i].Target < out[j].Target
	})

	var auto []staging.Item
	for _, it := range in.AutoShared {
		if it.Touched().After(in.Now.Add(-window)) {
			auto = append(auto, it)
		}
	}

	return Summary{
		Spaces: out, Nominations: in.Pending, AutoShared: auto, Window: formatWindow(cfg.Settings.StatusWindow, window),
		AutoProjects: autoProjects(cfg), LastScan: in.LastScan, Replay: in.Replay,
		Unreadable: in.Unreadable, UnreadableAt: in.UnreadableAt, ScansStopped: in.ScansStopped,
	}
}

// tally counts one space's share events and assembles its people: you
// first, then everyone else by how much they've shared. A share is
// retracted when a later unshare in the same space names its head fact.
func tally(s *Space, events []sharing.LogEntry, readers []string, isYou map[string]bool, you []string, recentFrom time.Time) []Person {
	type unshare struct {
		when time.Time
		ids  map[string]bool
	}
	var unshares []unshare
	for _, e := range events {
		if e.Event != "unshare" {
			continue
		}
		ids := map[string]bool{}
		for _, id := range e.FactIDs {
			ids[id] = true
		}
		unshares = append(unshares, unshare{e.When, ids})
	}

	people := map[string]*Person{}
	youID := ""
	if len(you) > 0 {
		youID = you[len(you)-1] // the account when known, else the stamp
	}
	person := func(id string) *Person {
		if isYou[id] {
			id = youID
		}
		if p, ok := people[id]; ok {
			return p
		}
		p := &Person{ID: id, You: id == youID && youID != ""}
		people[id] = p
		return p
	}
	if youID != "" {
		person(youID).Reader = true
	}
	for _, r := range readers {
		person(r).Reader = true
	}

	for _, e := range events {
		if e.Event != "share" {
			continue
		}
		retracted := false
		for _, u := range unshares {
			if !u.when.Before(e.When) && u.ids[e.FactID] {
				retracted = true
				break
			}
		}
		if retracted {
			s.Retracted++
			continue
		}
		s.Shared++
		s.SharedFacts += max(len(e.FactIDs), 1)
		if !e.When.Before(recentFrom) {
			s.Recent++
		}
		if s.First.IsZero() || e.When.Before(s.First) {
			s.First = e.When
		}
		if e.Person != "" {
			person(e.Person).Shared++
		}
	}

	var out []Person
	for _, p := range people {
		out = append(out, *p)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].You != out[j].You {
			return out[i].You
		}
		if out[i].Shared != out[j].Shared {
			return out[i].Shared > out[j].Shared
		}
		return out[i].ID < out[j].ID
	})
	return out
}

func neverTitles(rules []staging.Rule) []string {
	var out []string
	seen := map[string]bool{}
	for _, r := range rules {
		if r.Title != "" && !seen[r.Title] {
			seen[r.Title] = true
			out = append(out, r.Title)
		}
	}
	return out
}

func autoProjects(cfg staging.RulesConfig) map[string]string {
	out := map[string]string{}
	for _, p := range cfg.Projects {
		if p.Mode == staging.ModeShare {
			target := p.Target
			if target == "" {
				target = cfg.DefaultTarget()
			}
			out[p.Project] = p.Mode + " → " + target
		}
	}
	return out
}

// simpleWindow is a window spelled the way `share log --since` reads it.
var simpleWindow = regexp.MustCompile(`^[1-9][0-9]*[mhdw]$`)

// formatWindow renders the status window for display and for the
// `share log --since` hint: the rules file's own spelling when it is
// already simple ("48h"), else whole days, hours or minutes.
func formatWindow(spelled string, d time.Duration) string {
	if simpleWindow.MatchString(spelled) {
		return spelled
	}
	day := 24 * time.Hour
	switch {
	case d >= day && d%day == 0:
		return strconv.Itoa(int(d/day)) + "d"
	case d%time.Hour == 0:
		return strconv.Itoa(int(d/time.Hour)) + "h"
	}
	return strconv.Itoa(int(d.Round(time.Minute)/time.Minute)) + "m"
}
