package sharestatus

import (
	"reflect"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

type fakeRoster map[string][]string

func (f fakeRoster) Readers(target string) ([]string, bool) {
	r, ok := f[target]
	return r, ok
}

var now = time.Date(2026, 9, 29, 16, 0, 0, 0, time.UTC)

func share(target, person, head string, ago time.Duration) sharing.LogEntry {
	return sharing.LogEntry{When: now.Add(-ago), Person: person, Event: "share", FactID: head, FactIDs: []string{head}, Target: target}
}

func unshare(target, person string, ago time.Duration, ids ...string) sharing.LogEntry {
	return sharing.LogEntry{When: now.Add(-ago), Person: person, Event: "unshare", FactID: ids[0], FactIDs: ids, Target: target}
}

func find(t *testing.T, sum Summary, target string) Space {
	t.Helper()
	for _, s := range sum.Spaces {
		if s.Target == target {
			return s
		}
	}
	t.Fatalf("no space %q in %+v", target, sum.Spaces)
	return Space{}
}

func TestComputeCountsAndPeople(t *testing.T) {
	day := 24 * time.Hour
	in := Input{
		Config: staging.RulesConfig{
			Settings: staging.Settings{DefaultTarget: "team"},
			Rules:    []staging.Rule{{Title: "work", Criteria: "work stuff", Mode: staging.ModeShare}},
			Never:    []staging.Rule{{Title: "personal"}},
		},
		Log: []sharing.LogEntry{
			// Your older shares carry the device stamp, newer the account:
			// one person either way.
			share("team", "dan@laptop", "a", 30*day),
			// A span of three facts is one share, three facts placed.
			{When: now.Add(-2 * day), Person: "dan@example.com", Event: "share", FactID: "b", FactIDs: []string{"b", "b2", "b3"}, Target: "team"},
			share("team", "alice", "c", 1*day),
			share("team", "alice", "d", 40*day),
			unshare("team", "alice", 39*day, "d"),
			// A reshare after its unshare stands.
			share("team", "alice", "d", 3*day),
			// An unshare of another space doesn't retract here.
			unshare("elsewhere", "alice", 0, "c"),
		},
		You:    []string{"dan@laptop", "dan@example.com"},
		Roster: fakeRoster{"team": {"dan@example.com", "alice", "jo"}},
		Now:    now,
	}
	sum := Compute(in)
	sp := find(t, sum, "team")
	if sp.Shared != 4 || sp.Retracted != 1 || sp.Recent != 3 {
		t.Errorf("shared/retracted/recent = %d/%d/%d, want 4/1/3", sp.Shared, sp.Retracted, sp.Recent)
	}
	if sp.SharedFacts != 6 {
		t.Errorf("shared facts = %d, want 6: the standing shares' facts", sp.SharedFacts)
	}
	if !sp.First.Equal(now.Add(-30 * day)) {
		t.Errorf("first = %v, want the oldest standing share", sp.First)
	}
	want := []Person{
		{ID: "dan@example.com", You: true, Reader: true, Shared: 2},
		{ID: "alice", Reader: true, Shared: 2},
		{ID: "jo", Reader: true},
	}
	if !reflect.DeepEqual(sp.People, want) {
		t.Errorf("people = %+v\nwant %+v", sp.People, want)
	}
	if !sp.RosterComplete {
		t.Error("roster answered, so it is complete")
	}
	if !reflect.DeepEqual(sp.Never, []string{"personal"}) || len(sp.Rules) != 1 || sp.Rules[0].Mode != staging.ModeShare {
		t.Errorf("rules/never = %+v / %v", sp.Rules, sp.Never)
	}
	if sum.Window != "7d" {
		t.Errorf("window = %q, want the 7d default", sum.Window)
	}
}

func TestComputeSpacesAndIncompleteRoster(t *testing.T) {
	in := Input{
		Config: staging.RulesConfig{
			Settings: staging.Settings{DefaultTarget: "team", StatusWindow: "48h"},
			Rules:    []staging.Rule{{Title: "bench", Mode: staging.ModeDraft, Target: "perf"}},
			Projects: []staging.ProjectRule{
				{Project: "infra-repo", Mode: staging.ModeShare, Target: "alice/infra"},
				{Project: "perf", Never: []staging.Rule{{Title: "customers"}}},
			},
			Never: []staging.Rule{{Title: "personal"}},
		},
		Granted: []string{"granted-only"},
		Log: []sharing.LogEntry{
			share("manual", "dan", "a", time.Hour),      // you shared here: a space
			share("read-only", "alice", "b", time.Hour), // only others: not yours
			share("alice/infra", "alice", "c", time.Hour),
		},
		You:    []string{"dan"},
		Roster: fakeRoster{"team": nil, "perf": {"dan", "priya"}, "manual": nil, "granted-only": {"jo"}},
		Now:    now,
	}
	sum := Compute(in)
	var targets []string
	for _, s := range sum.Spaces {
		targets = append(targets, s.Target)
	}
	if want := []string{"team", "alice/infra", "granted-only", "manual", "perf"}; !reflect.DeepEqual(targets, want) {
		t.Errorf("spaces = %v, want %v (default first, read-only excluded)", targets, want)
	}
	if sum.Window != "48h" {
		t.Errorf("window = %q, want the rules file's 48h", sum.Window)
	}
	if got := find(t, sum, "perf").Never; !reflect.DeepEqual(got, []string{"personal", "customers"}) {
		t.Errorf("perf never = %v, want global plus its own", got)
	}
	infra := find(t, sum, "alice/infra")
	if infra.RosterComplete {
		t.Error("the roster had no answer for alice/infra")
	}
	if len(infra.Rules) != 1 || infra.Rules[0].Project != "infra-repo" || infra.Rules[0].Title != "" {
		t.Errorf("infra rules = %+v, want the project share default", infra.Rules)
	}
	// Incomplete: you plus whoever has shared, nothing implied about access.
	if len(infra.People) != 2 || !infra.People[0].You || infra.People[1].ID != "alice" {
		t.Errorf("infra people = %+v", infra.People)
	}
}

func TestFormatWindow(t *testing.T) {
	for _, c := range []struct {
		spelled string
		d       time.Duration
		want    string
	}{
		{"", 7 * 24 * time.Hour, "7d"},
		{"48h", 48 * time.Hour, "48h"},
		{"2w", 14 * 24 * time.Hour, "2w"},
		{"36h0m", 36 * time.Hour, "36h"},
		{"1h30m", 90 * time.Minute, "90m"},
	} {
		if got := formatWindow(c.spelled, c.d); got != c.want {
			t.Errorf("formatWindow(%q) = %q, want %q", c.spelled, got, c.want)
		}
	}
}
