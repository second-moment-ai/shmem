package staging

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/sharing"
)

// liveLLM answers the live classifier with a scripted answer and records
// the prompts it saw.
type liveLLM struct {
	answer string
	mu     *sync.Mutex
	seen   *[]string
}

func (s liveLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (s liveLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (s liveLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (s liveLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (s liveLLM) CanGenerate() bool                              { return true }
func (s liveLLM) Generate(prompt string) (string, error) {
	s.mu.Lock()
	*s.seen = append(*s.seen, prompt)
	s.mu.Unlock()
	switch {
	case strings.Contains(prompt, checkPrompt):
		return cleanCheck, nil
	case strings.Contains(prompt, "Live share classifier"):
		return s.answer, nil
	}
	return "TITLE: ignored\n\nAgent wrote the distilled body.", nil
}

const liveRulesYAML = `settings:
  live: true
rules:
  - title: gotchas
    criteria: gotcha stuff
    mode: share
    target: team-memories
  - title: decisions
    criteria: decision stuff
    mode: draft
`

func TestLiveRulesSplitByMode(t *testing.T) {
	cfg, err := ParseRules([]byte(liveRulesYAML))
	if err != nil {
		t.Fatal(err)
	}
	live := cfg.liveRules()
	if len(live) != 1 || live[0].Title != "gotchas" || live[0].Target != "team-memories" {
		t.Errorf("live rules = %+v, want only the share-mode rule", live)
	}
	batch := cfg.batchRules("")
	if len(batch) != 1 || batch[0].Title != "decisions" {
		t.Errorf("batch rules = %+v, want only the draft rule", batch)
	}
	cfg.Settings.Live = false
	if got := cfg.batchRules(""); len(got) != 2 {
		t.Errorf("without live, the batch scan keeps every rule: %+v", got)
	}
}

func TestLiveScanSharesRawMoment(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, liveRulesYAML)
	var mu sync.Mutex
	var seen []string
	l := liveLLM{answer: `[{"title": "The gotcha", "rule": "gotchas", "facts": ["N1", "N2"], "form": "raw", "never": []}]`, mu: &mu, seen: &seen}
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
	res, _, err := LiveScan(pub, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || len(res.AutoShared[0].FactIDs) != 2 {
		t.Fatalf("live scan shared %+v, want one raw share of two facts", res.AutoShared)
	}
	got := map[string]bool{}
	for _, id := range res.AutoShared[0].FactIDs {
		got[id] = true
	}
	if !got[string(ids[0])] || !got[string(ids[1])] {
		t.Errorf("shared %v, want the first two facts", res.AutoShared[0].FactIDs)
	}
	if len(seen) != 1 || strings.Contains(seen[0], "decision stuff") {
		t.Errorf("one classifier call with only share-mode rules; prompts: %d", len(seen))
	}

	// The next pass sees the same records as context, not as new, and
	// the share as recently shared.
	seedScanFacts(t, dbPath, "proj", 1)
	l.answer = `[]`
	if _, _, err := LiveScan(pub, l, nil); err != nil {
		t.Fatal(err)
	}
	last := seen[len(seen)-1]
	if !strings.Contains(last, "[C1]") || !strings.Contains(last, "RECENTLY SHARED") || !strings.Contains(last, "[N1]") || strings.Contains(last, "[N2]") {
		t.Errorf("second pass prompt lacks context/recently-shared/new split:\n%s", last)
	}
}

func TestLiveScanNeverRuleDowngradesRaw(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 2)
	writeRules(t, root, liveRulesYAML+"never:\n  - title: credentials\n    criteria: secrets\n")
	var mu sync.Mutex
	var seen []string
	l := liveLLM{answer: `[{"title": "Leaky", "rule": "gotchas", "facts": ["N1"], "form": "raw", "never": ["credentials"]}]`, mu: &mu, seen: &seen}
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
	res, _, err := LiveScan(pub, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.AutoShared {
		for _, id := range a.FactIDs {
			if id == string(ids[0]) {
				t.Errorf("the raw record touching a NEVER rule was shared: %+v", a)
			}
		}
	}
	redacted := false
	for _, p := range seen {
		if strings.Contains(p, "You redact a passage") || strings.Contains(p, "short record") {
			redacted = true
		}
	}
	if !redacted {
		t.Errorf("a moment touching a NEVER rule must not ship raw; prompts seen: %d", len(seen))
	}
}

func TestTrimLog(t *testing.T) {
	log := [][]string{{"a", "b"}, {"c"}, {"d", "e", "f"}}
	t.Setenv("SHMEM_LIVE_LOG", "window")
	if got := trimLog(log, 4); len(got) != 2 || got[0][0] != "c" {
		t.Errorf("window trim = %v", got)
	}
	t.Setenv("SHMEM_LIVE_LOG", "")
	t.Setenv("SHMEM_LIVE_LOG_MAX", "5")
	if got := trimLog(log, 4); len(got) != 2 || got[0][0] != "c" {
		t.Errorf("session restart = %v, want the last two turns", got)
	}
	t.Setenv("SHMEM_LIVE_LOG_MAX", "10")
	if got := trimLog(log, 4); len(got) != 3 {
		t.Errorf("session under the cap grows append-only: %v", got)
	}
}

func TestLiveScanHandsOffMintedMoment(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 2)
	writeRules(t, root, liveRulesYAML)
	t.Setenv("SHMEM_LIVE_SLOW", "async")
	shared := make(chan struct{}, 1)
	OnLiveShared = func() { shared <- struct{}{} }
	defer func() { OnLiveShared = nil }()
	var mu sync.Mutex
	var seen []string
	l := liveLLM{answer: `[{"title": "Messy", "rule": "gotchas", "facts": ["N1", "N2"], "form": "narrate", "never": []}]`, mu: &mu, seen: &seen}
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
	res, tr, err := LiveScan(pub, l, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 || len(tr.Steps) < 2 || !strings.HasPrefix(tr.Steps[1], "handed off") {
		t.Fatalf("a minted moment should be handed off, not shared in the scan: %+v %v", res.AutoShared, tr.Steps)
	}
	select {
	case <-shared:
	case <-time.After(10 * time.Second):
		t.Fatal("handed-off moment never shared")
	}
	ib, _ := Open(root)
	defer ib.Close()
	items, _ := ib.List(StatusAutoShared)
	if len(items) != 1 || items[0].DistilledID == "" {
		t.Errorf("auto-shared items = %+v, want one minted share", items)
	}
}
