package staging

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// cleanCheck is a share check that finds nothing wrong.
const cleanCheck = `{"rule": "", "leaks": [], "confidence": 0.9, "reason": "fine"}`

// scanLLM answers the evaluator with a scripted nomination and the
// distiller with a canned body.
type scanLLM struct{ nomination string }

func (s scanLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (s scanLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (s scanLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (s scanLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (s scanLLM) CanGenerate() bool                              { return true }
func (s scanLLM) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, checkPrompt) {
		return cleanCheck, nil
	}
	if strings.Contains(prompt, "ACTIVITY LOG") {
		return s.nomination, nil
	}
	if strings.Contains(prompt, distill.TitlePromptLead) {
		return "", nil // no headline: the item keeps its title
	}
	return "TITLE: ignored\n\nAgent wrote the distilled body.", nil
}

func seedScanFacts(t *testing.T, dbPath, project string, n int) []types.FactID {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	var ids []types.FactID
	for i := 0; i < n; i++ {
		id, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: fmt.Sprintf("scan fact %d %s", i, strings.Repeat("x", i)),
			Source: types.SourceUser, Timestamp: time.Now().Add(-time.Hour), Project: project,
		})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	memDB.Save()
	return ids
}

func scanEnv(t *testing.T) (root, dbPath string) {
	t.Helper()
	root = t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // keep remotes.Load away from the real ~/.shmem
	t.Setenv("SHMEM_CALLER_USER", "dan")
	t.Setenv("SHMEM_SHARING", "on") // sharing is opt-in; these tests exercise it
	// The account's database directory, as it is outside tests: the
	// ledger and staging tables live there with the facts.
	return root, filepath.Join(root, "db")
}

func TestScanNominatesSpan(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")

	l := scanLLM{nomination: `[{"title": "The gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || len(res.AutoShared) != 0 {
		t.Fatalf("draft mode: %+v", res)
	}
	if res.Nominations[0].Distilled || res.Nominations[0].Facts != 2 {
		t.Errorf("span nomination expected: %+v", res.Nominations[0])
	}
	// Nothing is minted for a span, so it keeps the scan's title.
	if res.Nominations[0].Title != "The gotcha" {
		t.Errorf("span nomination title = %q, want the scan's %q", res.Nominations[0].Title, "The gotcha")
	}

	// Re-scan over the same span: full overlap with the pending
	// nomination, no new facts → no growth, no duplicate.
	res2, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Nominations) != 0 {
		t.Fatalf("re-scan must not duplicate: %+v", res2)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || len(pending[0].SourceIDs) != 2 {
		t.Fatalf("duplicate or grown nomination: %+v", pending)
	}
}

func TestScanDistillsWhenAsked(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\nnever:\n  - title: secrets\n    criteria: credentials\n")

	l := scanLLM{nomination: `[{"title": "Messy moment", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1, 2], "distill": true}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || !res.Nominations[0].Distilled {
		t.Fatalf("distilled nomination expected: %+v", res)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !pending[0].Narrated() || len(pending[0].ShipIDs) == 0 {
		t.Fatalf("nomination must carry its narrated lines: %+v", pending)
	}
	// Each line exists locally, marked narrated, with provenance.
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	f, gerr := memDB.Get(types.FactID(pending[0].ShipIDs[0]))
	memDB.Close()
	if gerr != nil || f == nil || f.Metadata["distilled_from"] == "" || !types.IsNarrated(*f) {
		t.Fatalf("narrated line missing its mark or provenance: %+v %v", f, gerr)
	}
}

func TestScanAutoShare(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, `rules:
  - title: gotchas
    criteria: gotcha stuff
    mode: share
    target: team-memories
`)
	l := scanLLM{nomination: `[{"title": "Auto span", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 {
		t.Fatalf("auto share: %+v", res)
	}
	a := res.AutoShared[0]
	if a.Target != "team-memories" || len(a.FactIDs) != 2 {
		t.Errorf("auto share shape: %+v", a)
	}
	// The space holds the facts THEMSELVES (memberships, not copies)
	// plus one "share" event.
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	spaceFacts, _ := memDB.Store.AllByProject("team-memories")
	memDB.Close()
	events, members := 0, 0
	for _, f := range spaceFacts {
		if f.Metadata["kind"] == "share-event" && f.Metadata["event"] == "share" {
			events++
		}
		if f.ID == ids[0] || f.ID == ids[1] {
			members++
		}
	}
	if events != 1 || members != 2 {
		t.Errorf("space contents: events=%d members=%d %v", events, members, spaceFacts)
	}
}

func TestScanDraftRulePreAimsTarget(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: perf\n    criteria: performance results\n    mode: draft\n    target: perf-notes\n")

	l := scanLLM{nomination: `[{"title": "Perf win", "summary": "s", "rule": "perf", "fact_indices": [0], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Target != "perf-notes" {
		t.Fatalf("pre-aimed nomination expected: %+v", res)
	}
	ids, target, err := ResolveNominationID(root, res.Nominations[0].ID)
	if err != nil || target != "perf-notes" || len(ids) != 1 {
		t.Fatalf("resolve: ids=%v target=%q err=%v", ids, target, err)
	}
}

func TestScanRespectsDiscardedSpans(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")

	l := scanLLM{nomination: `[{"title": "The gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("first scan: %+v %v", res, err)
	}
	if err := Discard(root, res.Nominations[0].ID, "dan", "test"); err != nil {
		t.Fatal(err)
	}

	res2, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res2.Nominations)+len(res2.Updated) != 0 {
		t.Fatalf("discarded span must never re-nominate: %+v", res2)
	}
}

// failDistillLLM nominates on the activity-log prompt but errors on the
// distillation prompt, so a distilled merge cannot complete.
type failDistillLLM struct{ nomination string }

func (s failDistillLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (s failDistillLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (s failDistillLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (s failDistillLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (s failDistillLLM) CanGenerate() bool                              { return true }
func (s failDistillLLM) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, checkPrompt) {
		return cleanCheck, nil
	}
	if strings.Contains(prompt, "ACTIVITY LOG") {
		return s.nomination, nil
	}
	if strings.Contains(prompt, distill.TitlePromptLead) {
		return "", nil // no headline: the item keeps its title
	}
	return "", fmt.Errorf("distill unavailable")
}

// A span whose facts belong to more than one project must never
// auto-share under a single project's share-mode rule — it drafts for
// review, closing the index-order policy bypass.
func TestScanCrossProjectSpanNeverAutoShares(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "strict", 1)
	seedScanFacts(t, dbPath, "loose", 1)
	// A share-mode rule on the laxer project.
	writeRules(t, root, "projects:\n  - project: loose\n    mode: share\n    target: g/loose\n    rules:\n      - title: gotchas\n        criteria: c\n")

	nom := `[{"title":"mixed","summary":"s","rule":"gotchas","fact_indices":[0,1],"distill":false}]`
	res, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 {
		t.Fatalf("cross-project span must not auto-share: %+v", res.AutoShared)
	}
	if len(res.Nominations) != 1 {
		t.Fatalf("cross-project span should draft: %+v", res)
	}
}

// A distilled nomination whose re-distillation fails on a merge must be
// left consistent: the span is NOT widened (source_ids and memory_id
// stay in sync) and no duplicate nomination is created.
func TestScanMergeDistillFailureLeavesConsistent(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: c\n")

	// First scan: a distilled nomination over facts [0,1] (distill ok).
	ok := scanLLM{nomination: `[{"title":"m","summary":"s","rule":"gotchas","fact_indices":[0,1],"distill":true}]`}
	if _, err := Scan(root, dbPath, ok, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	before, _ := ib.List(StatusStaged)
	ib.Close()
	if len(before) != 1 || len(before[0].SourceIDs) != 2 {
		t.Fatalf("setup: want one 2-fact distilled nomination, got %+v", before)
	}
	origDistilled := before[0].DistilledID

	// Second scan: an overlapping nomination adds fact [2], but distill
	// now fails.
	fail := failDistillLLM{nomination: `[{"title":"m2","summary":"s","rule":"gotchas","fact_indices":[1,2],"distill":true}]`}
	res, err := Scan(root, dbPath, fail, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Updated) != 0 {
		t.Errorf("a failed re-distill must not report an update: %+v", res.Updated)
	}
	ib, _ = Open(root)
	after, _ := ib.List(StatusStaged)
	ib.Close()
	if len(after) != 1 {
		t.Fatalf("failed merge must not create a duplicate: %+v", after)
	}
	if len(after[0].SourceIDs) != 2 {
		t.Errorf("span must not widen when re-distill fails: %v", after[0].SourceIDs)
	}
	if after[0].DistilledID != origDistilled {
		t.Errorf("distilled id must stay in sync with the (unwidened) span")
	}
}

// stubResolver swaps the scan's target resolver for one backed by a
// fixed listing (restored on cleanup).
func stubResolver(t *testing.T, refs []string, ok bool) {
	t.Helper()
	orig := newTargetResolver
	newTargetResolver = func() *sharing.TargetResolver {
		return sharing.NewTargetResolverFunc(func() ([]string, bool) { return refs, ok })
	}
	t.Cleanup(func() { newTargetResolver = orig })
}

// A rule aiming at a target the remote doesn't know must not produce
// dead-on-arrival nominations: the moment is staged UNAIMED for review,
// and the scan says why (issue #439).
func TestScanUnknownTargetNominatesUnaimed(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: draft\n    target: dan/shmem-team\n")
	stubResolver(t, []string{"dan@example.com/shmem-team"}, true)

	l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Target != "" {
		t.Fatalf("unknown target must nominate unaimed: %+v", res)
	}
	if len(res.Warnings) != 1 ||
		!strings.Contains(res.Warnings[0], `"dan/shmem-team"`) ||
		!strings.Contains(res.Warnings[0], `did you mean "dan@example.com/shmem-team"?`) {
		t.Errorf("warning must name the bad target and suggest the spelling: %v", res.Warnings)
	}
	// The staged item is unaimed too — sharing it won't hit the wall —
	// and carries the reason as its note, since the hook path never
	// surfaces the scan result.
	_, target, err := ResolveNominationID(root, res.Nominations[0].ID)
	if err != nil || target != "" {
		t.Errorf("staged aim: target=%q err=%v", target, err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || !strings.Contains(pending[0].Note, "aim dropped") {
		t.Errorf("staged item must carry the dropped-aim note: %+v", pending)
	}
}

// A share-mode rule with an unknown target falls back to a draft — it
// must not auto-share into a wall (the auto-share would fail closed and
// leave a blocked nomination the user has to untangle).
func TestScanUnknownTargetShareRuleFallsBackToDraft(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: share\n    target: dan/shmem-team\n")
	stubResolver(t, []string{"dan@example.com/shmem-team"}, true)

	l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("unknown target must not auto-share: %+v", res)
	}
	if len(res.Nominations) != 1 || len(res.Warnings) != 1 {
		t.Fatalf("expected one unaimed draft + one warning: %+v", res)
	}
}

// An unverifiable listing (no remote configured, remote unreachable)
// keeps the aim: the server stays the authority, and a network blip
// must not strip targets off nominations.
func TestScanUnverifiableListingKeepsAim(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: perf\n    criteria: c\n    mode: draft\n    target: dan/shmem-team\n")
	stubResolver(t, nil, false)

	l := scanLLM{nomination: `[{"title":"Perf win","summary":"s","rule":"perf","fact_indices":[0],"distill":false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Target != "dan/shmem-team" {
		t.Fatalf("unverifiable must keep the aim: %+v", res)
	}
	if len(res.Warnings) != 0 {
		t.Errorf("unverifiable must not warn: %v", res.Warnings)
	}
}

// The scan cursor advances to the newest fact actually evaluated, not
// wall-clock now — otherwise facts written during the LLM calls fall
// into the gap and are skipped forever.
func TestScanCursorAdvancesToEvaluatedNotNow(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3) // all stamped ~1h ago
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: c\n")

	l := scanLLM{nomination: `[{"title":"g","summary":"s","rule":"gotchas","fact_indices":[0,1],"distill":false}]`}
	if _, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	cursor := LastEval(root)
	if time.Since(cursor) < 30*time.Minute {
		t.Errorf("cursor jumped to ~now (%v ago); it must sit at the newest evaluated fact (~1h ago)", time.Since(cursor).Round(time.Minute))
	}
}

// titledLLM nominates with the scan's title and distills under a
// different, fixed title — the two separate model calls disagreeing.
type titledLLM struct{ nomination, distilledTitle string }

func (s titledLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (s titledLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (s titledLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (s titledLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (s titledLLM) CanGenerate() bool                              { return true }
func (s titledLLM) Generate(prompt string) (string, error) {
	if strings.Contains(prompt, checkPrompt) {
		return cleanCheck, nil
	}
	if strings.Contains(prompt, "ACTIVITY LOG") {
		return s.nomination, nil
	}
	if strings.Contains(prompt, distill.TitlePromptLead) {
		return "", nil // no headline: the item keeps its title
	}
	return "TITLE: " + s.distilledTitle + "\n\nAgent wrote the distilled body.", nil
}

// A distilled nomination is named for the fact that ships, not for the
// scan's summary of the span (#530): the scan and the distiller are
// separate model calls and can describe the same span differently, and
// the auto-share notice and nomination lists read the item's title.
func TestScanDistilledItemTakesTheDistilledTitle(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: c\n")
	since := time.Now()

	l := titledLLM{
		nomination:     `[{"title":"PR rebuilt and merged","summary":"s","rule":"gotchas","fact_indices":[0,1],"distill":true}]`,
		distilledTitle: "PR conflict resolved; ready to merge",
	}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || res.Nominations[0].Title != l.distilledTitle {
		t.Fatalf("scan result title = %+v, want the distilled title %q", res.Nominations, l.distilledTitle)
	}
	delta, err := DeltaSince(root, since)
	if err != nil {
		t.Fatal(err)
	}
	if len(delta.Drafts) != 1 || delta.Drafts[0].Title != l.distilledTitle {
		t.Fatalf("notice title = %+v, want the distilled title %q", delta.Drafts, l.distilledTitle)
	}
	memDB, _ := db.Open(dbPath, llm.NewMockLLM(), nil)
	f, _ := memDB.Get(types.FactID(delta.Drafts[0].ShipIDs[0]))
	memDB.Close()
	if f == nil || f.Metadata["narration_title"] != l.distilledTitle {
		t.Fatalf("the shipped narration's title doesn't match the item title: %+v", f)
	}

	// A merge re-distills over the widened span; the item takes the new
	// distillation's title along with its content.
	merged := titledLLM{
		nomination:     `[{"title":"something else","summary":"s","rule":"gotchas","fact_indices":[1,2],"distill":true}]`,
		distilledTitle: "Merged and released",
	}
	if _, err := Scan(root, dbPath, merged, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	pending, _ := ib.List(StatusStaged)
	ib.Close()
	if len(pending) != 1 || len(pending[0].SourceIDs) != 3 || pending[0].Title != merged.distilledTitle {
		t.Fatalf("after merge: %+v, want one 3-fact item titled %q", pending, merged.distilledTitle)
	}
}

// A fact shared before it was placed in its own project reads as the
// share's target (its oldest membership). The scan judges it under the
// project it lives in, so its moment is aimed by that project's rules.
// One with no project of its own keeps the target's, and is held for
// review as before; one in a project that is a target and a source
// keeps that project's rules.
func TestScanJudgesASharedFactByItsHomeProject(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "pub", 2)
	native := seedScanFacts(t, dbPath, "mid", 1)
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []struct {
		id      types.FactID
		project string
	}{{ids[0], "home"}, {native[0], "home"}} {
		// An hour on, so the first membership stays the oldest.
		if _, err := memDB.Store.AddMembership(m.id, m.project, "dan", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	memDB.Close()
	writeRules(t, root, "rules:\n  - title: notes\n    criteria: c\n"+
		"projects:\n  - project: home\n    rules:\n      - title: gotchas\n        criteria: c\n        target: pub\n"+
		"      - title: relay\n        criteria: c\n        target: mid\n"+
		"  - project: mid\n    rules:\n      - title: onward\n        criteria: c\n        target: far\n")

	nom := `[{"title":"homed","summary":"s","rule":"gotchas","fact_indices":[0],"distill":false},` +
		`{"title":"homeless","summary":"s","rule":"gotchas","fact_indices":[1],"distill":false},` +
		`{"title":"source","summary":"s","rule":"onward","fact_indices":[2],"distill":false}]`
	if _, err := Scan(root, dbPath, scanLLM{nomination: nom}, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	ib, _ := Open(root)
	items, _ := ib.List(StatusStaged)
	ib.Close()
	got := map[string]Item{}
	for _, it := range items {
		got[it.Title] = it
	}
	if it := got["homed"]; it.Project != "home" || it.Target != "pub" {
		t.Errorf("homed: project %q target %q; want home, aimed at pub", it.Project, it.Target)
	}
	if it := got["homeless"]; it.Project != "pub" || it.Target != "" {
		t.Errorf("homeless: project %q target %q; want it left in pub, unaimed", it.Project, it.Target)
	}
	if it := got["source"]; it.Project != "mid" || it.Target != "far" {
		t.Errorf("source: project %q target %q; want mid's own rule, aimed at far", it.Project, it.Target)
	}
}
