package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
)

type fixedRoster map[string][]string

func (f fixedRoster) Readers(target string) ([]string, bool) {
	r, ok := f[target]
	return r, ok
}

func TestPrintShareStatusMultipleSpaces(t *testing.T) {
	now := time.Date(2026, 9, 29, 16, 0, 0, 0, time.Local)
	day := 24 * time.Hour
	ev := func(target, person, head string, ago time.Duration) sharing.LogEntry {
		return sharing.LogEntry{When: now.Add(-ago), Person: person, Event: "share", FactID: head, FactIDs: []string{head}, Target: target}
	}
	sum := sharestatus.Compute(sharestatus.Input{
		Config: staging.RulesConfig{
			Settings: staging.Settings{DefaultTarget: "team-notes"},
			Rules: []staging.Rule{
				{Title: "decisions", Criteria: "Architecture and\n  dependency decisions", Mode: staging.ModeShare},
				{Title: "benchmarks", Criteria: "Benchmark results and methodology changes", Target: "perf-notes"},
			},
			Never:    []staging.Rule{{Title: "credentials"}, {Title: "personal"}},
			Projects: []staging.ProjectRule{{Project: "perf-notes", Never: []staging.Rule{{Title: "customer-names"}}}},
		},
		Pending: []staging.Item{
			{ID: "n-1a2b3c4d", Title: "Retry policy for the export job", SourceIDs: make([]string, 7), Rule: "default", DistilledID: "f1"},
			{ID: "n-5e6f7a8b", Title: "p99 regression bisected", SourceIDs: make([]string, 3), Rule: "benchmarks", Target: "perf-notes"},
		},
		Log: []sharing.LogEntry{
			ev("team-notes", "dan@example.com", "a", 2*day),
			ev("team-notes", "alice", "b", 1*day),
			ev("team-notes", "alice", "c", 20*day),
			ev("perf-notes", "dan@example.com", "d", 20*day),
		},
		You:      []string{"dan@laptop", "dan@example.com"},
		Roster:   fixedRoster{"team-notes": {"dan@example.com", "alice"}, "perf-notes": nil},
		Now:      now,
		LastScan: now.Add(-38 * time.Minute),
	})
	var buf bytes.Buffer
	printShareStatus(&buf, sum, now, func(string) bool { return false })
	out := buf.String()
	t.Log("\n" + out)

	for _, want := range []string{
		"Sharing with team-notes (you, alice)\n",
		"auto    decisions  Architecture and dependency decisions\n",
		"never   credentials · personal\n",
		"3 shared since Sep 9 · 1 by you, 2 by alice · 2 in the last 7d\n",
		"Sharing with perf-notes (only you: no one has access yet)\n",
		"review  benchmarks",
		"never   credentials · personal · customer-names\n",
		"1 shared since Sep 9 · all by you · none in the last 7d\n",
		"Awaiting review (2):\n",
		"distilled  Retry policy for the export job",
		"→ team-notes",
		"→ perf-notes",
		"History: shmem share log --since 7d · last scan 15:22\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q", want)
		}
	}
}

func TestPrintShareStatusIncompleteRosterAndEmpty(t *testing.T) {
	now := time.Now()
	sum := sharestatus.Compute(sharestatus.Input{
		Config: staging.RulesConfig{Settings: staging.Settings{DefaultTarget: "alice/infra"}},
		You:    []string{"dan"},
		Roster: fixedRoster{},
		Now:    now,
	})
	var buf bytes.Buffer
	printShareStatus(&buf, sum, now, nil)
	out := buf.String()
	for _, want := range []string{
		"Sharing with alice/infra (you; couldn't reach the server for everyone with access)\n",
		"  Nothing shared yet.\n",
		"Nothing awaiting review.\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q in:\n%s", want, out)
		}
	}
	// One space: no per-nomination target column.
	if strings.Contains(out, "→") {
		t.Errorf("single-space output should not aim nominations:\n%s", out)
	}
}

func TestPrintShareStatusUnreadableSkips(t *testing.T) {
	now := time.Now()
	in := sharestatus.Input{
		Config: staging.RulesConfig{Settings: staging.Settings{DefaultTarget: "team"}},
		You:    []string{"dan"}, Roster: fixedRoster{}, Now: now,
	}
	var buf bytes.Buffer
	printShareStatus(&buf, sharestatus.Compute(in), now, nil)
	if strings.Contains(buf.String(), "Skipped") {
		t.Errorf("no skips, but status mentions them:\n%s", buf.String())
	}

	in.Unreadable, in.UnreadableAt = 42, now
	buf.Reset()
	printShareStatus(&buf, sharestatus.Compute(in), now, nil)
	if !strings.Contains(buf.String(), "Skipped 42 facts: the scan model's answer for them could not be read") {
		t.Errorf("status should name the skipped facts:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), "Scans have stopped") {
		t.Errorf("scans still skipping, but status says they stopped:\n%s", buf.String())
	}

	in.ScansStopped = true
	buf.Reset()
	printShareStatus(&buf, sharestatus.Compute(in), now, nil)
	if !strings.Contains(buf.String(), "Scans have stopped") {
		t.Errorf("status should say scans stopped at the cap:\n%s", buf.String())
	}
}

// The scan's narrated label counts the facts it ships, as share show does.
func TestScanResultCountsNarratedFacts(t *testing.T) {
	out := captureStdout(t, func() {
		printScanResult(staging.ScanResult{Evaluated: 3, Nominations: []staging.NomInfo{
			{ID: "n-1", Title: "t", Rule: "r", Facts: 3, Ships: 4, Distilled: true}}})
	})
	if !strings.Contains(out, "narrated from 3 fact(s) as 4 facts") {
		t.Fatalf("label should count both: %q", out)
	}
}

// The status list counts the facts a narration ships, as scan and
// share show do.
func TestPrintShareStatusCountsNarratedFacts(t *testing.T) {
	now := time.Now()
	sum := sharestatus.Compute(sharestatus.Input{
		Config: staging.RulesConfig{Settings: staging.Settings{DefaultTarget: "team-notes"}},
		Pending: []staging.Item{{ID: "n-1a2b3c4d", Title: "Narrated", SourceIDs: make([]string, 3),
			ShipIDs: make([]string, 4), Form: staging.FormNarrate, Rule: "default"}},
		You:    []string{"dan"},
		Roster: fixedRoster{"team-notes": {"dan"}},
		Now:    now,
	})
	var buf bytes.Buffer
	printShareStatus(&buf, sum, now, nil)
	if !strings.Contains(buf.String(), "(n-1a2b3c4d · narrated from 3 fact(s) as 4 facts") {
		t.Errorf("want the narrated count in the status list:\n%s", buf.String())
	}
}
