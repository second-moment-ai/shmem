package staging

import (
	"database/sql"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

const twoShareRules = `rules:
  - title: team
    criteria: work on the storage layer
    mode: share
    target: team-notes
  - title: bugs
    criteria: storage-layer misbehavior someone complained about
    mode: share
    target: bug-reports
`

// spaceMembers counts how many of ids are members of project space.
func spaceMembers(t *testing.T, dbPath, space string, ids []types.FactID) int {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	fs, _ := memDB.Store.AllByProject(space)
	n := 0
	for _, f := range fs {
		for _, id := range ids {
			if f.ID == id {
				n++
			}
		}
	}
	return n
}

// wantBothTargets asserts that both targets received exactly the facts
// at the given indices.
func wantBothTargets(t *testing.T, dbPath string, ids []types.FactID, team, bugs []int) {
	t.Helper()
	pick := func(idx []int) []types.FactID {
		var out []types.FactID
		for _, i := range idx {
			out = append(out, ids[i])
		}
		return out
	}
	if got := spaceMembers(t, dbPath, "team-notes", ids); got != len(team) || spaceMembers(t, dbPath, "team-notes", pick(team)) != len(team) {
		t.Errorf("team-notes holds %d of the facts, want exactly %v", got, team)
	}
	if got := spaceMembers(t, dbPath, "bug-reports", ids); got != len(bugs) || spaceMembers(t, dbPath, "bug-reports", pick(bugs)) != len(bugs) {
		t.Errorf("bug-reports holds %d of the facts, want exactly %v", got, bugs)
	}
}

func autoSharedTargets(res ScanResult) map[string]int {
	targets := map[string]int{}
	for _, a := range res.AutoShared {
		targets[a.Target]++
	}
	return targets
}

// One moment cited under two share rules aimed at different targets is
// shared to both.
func TestScanTwoShareRulesSameSpan(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false},
	 {"title": "B", "summary": "s", "rule": "bugs", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 || got["bug-reports"] != 1 || len(res.Updated) != 0 {
		t.Fatalf("want one auto-share per target and no merge: %+v", res)
	}
	wantBothTargets(t, dbPath, ids, []int{0, 1}, []int{0, 1})
}

// Overlapping spans under two targets: each target gets its own span,
// and the first auto-shared item is never widened.
func TestScanTwoShareRulesOverlappingSpan(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false},
	 {"title": "B", "summary": "s", "rule": "bugs", "fact_indices": [1, 2], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 || got["bug-reports"] != 1 || len(res.Updated) != 0 {
		t.Fatalf("want one auto-share per target and no merge: %+v", res)
	}
	wantBothTargets(t, dbPath, ids, []int{0, 1}, []int{1, 2})
	ib, _ := Open(root)
	items, _ := ib.List(StatusAutoShared)
	ib.Close()
	for _, it := range items {
		if len(it.SourceIDs) != 2 {
			t.Errorf("auto-shared item %s (%s) widened to %d facts", it.ID, it.Target, len(it.SourceIDs))
		}
	}
}

// A later scan nominating an already-shared span under a rule aimed at
// another target still shares it there.
func TestScanTwoShareRulesSecondScan(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	l1 := scanLLM{nomination: `[{"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false}]`}
	if _, err := Scan(root, dbPath, l1, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	l2 := scanLLM{nomination: `[{"title": "B", "summary": "s", "rule": "bugs", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l2, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["bug-reports"] != 1 || len(got) != 1 {
		t.Fatalf("second scan must share to bug-reports: %+v", res)
	}
	wantBothTargets(t, dbPath, ids, []int{0, 1}, []int{0, 1})

	// A third scan re-citing the span under the first rule is a
	// duplicate for that target.
	res, err = Scan(root, dbPath, l1, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty() {
		t.Fatalf("re-citing a span already shared to its target must be a no-op: %+v", res)
	}
}

// Distilled nominations distill per target and share to both.
func TestScanTwoShareRulesSameSpanDistilled(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": true},
	 {"title": "B", "summary": "s", "rule": "bugs", "fact_indices": [0, 1], "distill": true}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 || got["bug-reports"] != 1 {
		t.Fatalf("want one distilled auto-share per target: %+v", res)
	}
	if res.AutoShared[0].FactIDs[0] == res.AutoShared[1].FactIDs[0] {
		t.Errorf("each target must get its own distillation, both got %s", res.AutoShared[0].FactIDs[0])
	}
}

// Two share rules aimed at the SAME target still share a moment once.
func TestScanTwoShareRulesSameTargetSharesOnce(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, strings.ReplaceAll(twoShareRules, "bug-reports", "team-notes"))
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false},
	 {"title": "B", "summary": "s", "rule": "bugs", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 || len(res.Nominations) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("want exactly one share: %+v", res)
	}
	if got := spaceMembers(t, dbPath, "team-notes", ids); got != 2 {
		t.Errorf("team-notes holds %d facts, want 2", got)
	}
}

// A single rule behaves as before: overlapping nominations merge into
// one staged item, and re-scans produce no duplicates.
func TestScanSingleRuleNoDuplicates(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: team\n    criteria: work on the storage layer\n    target: team-notes\n")
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false},
	 {"title": "A2", "summary": "s", "rule": "team", "fact_indices": [1, 2], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || len(res.Updated) != 1 || res.Updated[0].Facts != 3 {
		t.Fatalf("overlapping nominations under one rule must merge: %+v", res)
	}
	res, err = Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 0 {
		t.Fatalf("re-scan must not duplicate: %+v", res)
	}
	ib, _ := Open(root)
	all, _ := ib.List("")
	ib.Close()
	if len(all) != 1 || len(all[0].SourceIDs) != 3 || all[0].Target != "team-notes" {
		t.Fatalf("want one staged item over all three facts: %+v", all)
	}

	// The same holds for a share rule: a re-scan shares nothing new.
	root, dbPath = scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: team\n    criteria: work on the storage layer\n    mode: share\n    target: team-notes\n")
	one := scanLLM{nomination: `[{"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false}]`}
	for i := 0; i < 2; i++ {
		res, err = Scan(root, dbPath, one, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		if want := 1 - i; len(res.AutoShared) != want || len(res.Nominations) != 0 || len(res.Blocked) != 0 {
			t.Fatalf("scan %d: want %d auto-share(s): %+v", i+1, want, res)
		}
	}
}

// Overlapping spans under one share rule: the second shares only the
// facts the first didn't, instead of being blocked by the overlap.
func TestScanSameTargetOverlapSharesDelta(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: team\n    criteria: work on the storage layer\n    mode: share\n    target: team-notes\n")
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false},
	 {"title": "A2", "summary": "s", "rule": "team", "fact_indices": [1, 2], "distill": false}]`}
	for i := 0; i < 2; i++ {
		res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		if want := 2 * (1 - i); len(res.AutoShared) != want || len(res.Blocked) != 0 || len(res.Nominations) != 0 {
			t.Fatalf("scan %d: want %d auto-shares and nothing blocked: %+v", i+1, want, res)
		}
	}
	if got := spaceMembers(t, dbPath, "team-notes", ids); got != 3 {
		t.Errorf("team-notes holds %d of the facts, want all 3", got)
	}
	ib, _ := Open(root)
	items, _ := ib.List(StatusAutoShared)
	ib.Close()
	spans := map[int]int{}
	for _, it := range items {
		spans[len(it.SourceIDs)]++
	}
	if len(items) != 2 || spans[2] != 1 || spans[1] != 1 {
		t.Fatalf("want a 2-fact share and a 1-fact delta share: %+v", items)
	}
}

// The evaluator sees each rule's target and each coverage entry's
// target, so "already captured" can be judged per target.
func TestEvaluatePromptLabelsTargets(t *testing.T) {
	var prompt string
	l := promptLLM{out: "[]", prompt: &prompt}
	cfg := RulesConfig{Rules: []Rule{
		{Title: "bugs", Criteria: "storage misbehavior", Target: "bug-reports"},
		{Title: "team", Criteria: "storage work", Mode: ModeShare}, // shares to the default target
		{Title: "ideas", Criteria: "loose ideas"},                  // draft, unaimed
	}}
	pending := []Item{{Title: "Pending moment", Target: "team-notes"}}
	if _, err := Evaluate(l, testFacts(1), cfg.aimedRulesFor(""), nil, coverageTitles(pending, nil)); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`- "bugs": storage misbehavior (target: bug-reports)`,
		`- "team": storage work (target: team-memories)`,
		"- \"ideas\": loose ideas\n",
		"- Pending moment (nominated for team-notes)",
		"one nomination per such target",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

type promptLLM struct {
	scriptedLLM
	out    string
	prompt *string
}

func (p promptLLM) Generate(prompt string) (string, error) {
	*p.prompt = prompt
	return p.out, nil
}

// A v1 staging.db (span-only unique index) imports into per-target span
// uniqueness, keeping its rows.
func TestStagingMigratesSpanIndexPerTarget(t *testing.T) {
	root := t.TempDir()
	conn, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		legacySchema,
		`DROP INDEX idx_items_span_target`,
		`CREATE UNIQUE INDEX idx_items_span ON items(span_hash)`,
		`PRAGMA user_version = 1`,
	} {
		if _, err := conn.Exec(stmt); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := conn.Exec(`INSERT INTO items (id, created, title, source_ids, span_hash, target) VALUES ('n-old', '2026-01-01T00:00:00Z', 'old', '["f1","f2"]', ?, 'team-notes')`,
		spanHash([]string{"f1", "f2"})); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	d, err := Open(root)
	if err != nil {
		t.Fatalf("migrating open: %v", err)
	}
	defer d.Close()
	if all, _ := d.List(""); len(all) != 1 {
		t.Fatalf("migration lost rows: %+v", all)
	}
	if ok, err := d.Add(Item{Title: "other target", SourceIDs: []string{"f2", "f1"}, Target: "bug-reports"}); !ok || err != nil {
		t.Errorf("same span, other target must be accepted: %v %v", ok, err)
	}
	if ok, err := d.Add(Item{Title: "dup", SourceIDs: []string{"f1", "f2"}, Target: "team-notes"}); ok || err != nil {
		t.Errorf("same span, same target must be refused as a duplicate: %v %v", ok, err)
	}
}

// Sharing a span member to one target resolves only that target's
// nomination; the other target's stays staged.
func TestResolveNominationByFactIsPerTarget(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, target := range []string{"team-notes", "bug-reports"} {
		if ok, err := ib.Add(Item{Title: target, SourceIDs: []string{"f1", "f2"}, Target: target}); !ok || err != nil {
			t.Fatalf("add %s: %v %v", target, ok, err)
		}
	}
	ib.Close()

	ResolveNomination(root, "f1", Placement{}, "bug-reports")

	ib, _ = Open(root)
	defer ib.Close()
	all, _ := ib.List("")
	for _, it := range all {
		want := StatusStaged
		if it.Target == "bug-reports" {
			want = StatusShared
		}
		if it.Status != want {
			t.Errorf("%s nomination is %s, want %s", it.Target, it.Status, want)
		}
	}
}

// A span already shared as an unaimed nomination is not re-nominated
// for a target, even when the ledger can't tie the share to its facts
// (a hand-edited share ships a fact with no provenance).
func TestScanSkipsSpanSettledUnaimed(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	ib, _ := Open(root)
	it := Item{ID: NewID(), Title: "earlier", SourceIDs: []string{string(ids[0]), string(ids[1])}}
	ib.Add(it)
	ib.SetStatus(it.ID, StatusShared, "")
	ib.Close()

	l := scanLLM{nomination: `[{"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty() {
		t.Fatalf("a settled span must not be re-shared: %+v", res)
	}
}

// An aimed nomination overlapping an unaimed staged one merges into it,
// as before, rather than staging the facts twice.
func TestScanAimedMergesIntoUnaimed(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: default\n    criteria: anything worth keeping\n  - title: team\n    criteria: work on the storage layer\n    target: team-notes\n")
	l := scanLLM{nomination: `[
	 {"title": "A", "summary": "s", "rule": "default", "fact_indices": [0, 1], "distill": false},
	 {"title": "B", "summary": "s", "rule": "team", "fact_indices": [1, 2], "distill": false}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 || len(res.Updated) != 1 || res.Updated[0].Facts != 3 {
		t.Fatalf("want one nomination grown to three facts: %+v", res)
	}
}

// A nomination the user moved to another target is the one for that
// target: a later scan of the same facts for it adds no second
// nomination, and an overlapping moment for it grows the moved one.
func TestScanMovedNominationCoversItsNewTarget(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: eng\n    criteria: work on the storage layer\n    target: eng\n  - title: notes\n    criteria: anything worth keeping\n    target: notes\n")
	scan := func(rule, idx string) ScanResult {
		t.Helper()
		l := scanLLM{nomination: `[{"title": "A", "summary": "s", "rule": "` + rule + `", "fact_indices": ` + idx + `, "distill": false}]`}
		res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res := scan("eng", "[0, 1]")
	if len(res.Nominations) != 1 {
		t.Fatalf("first scan: %+v", res)
	}
	id := res.Nominations[0].ID
	if _, err := Retarget(root, id, "notes", "", nil, "dan", ""); err != nil {
		t.Fatal(err)
	}

	if res = scan("notes", "[0, 1]"); len(res.Nominations) != 0 {
		t.Fatalf("the same facts for notes were nominated again: %+v", res)
	}
	if res = scan("notes", "[1, 2]"); len(res.Nominations) != 0 || len(res.Updated) != 1 || res.Updated[0].ID != id || res.Updated[0].Target != "notes" || res.Updated[0].Facts != 3 {
		t.Fatalf("an overlapping moment for notes must grow %s: %+v", id, res)
	}
	ib, _ := Open(root)
	all, _ := ib.List(StatusStaged)
	ib.Close()
	if len(all) != 1 || all[0].Aim() != "notes" {
		t.Fatalf("want one staged nomination aimed at notes: %+v", all)
	}
}

// Control: the publisher itself allows the same facts in two targets.
func TestPublisherSharesSameFactsToTwoTargets(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 2)
	pub := sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
	s := []string{string(ids[0]), string(ids[1])}
	if _, err := pub.Share(s, "team-notes"); err != nil {
		t.Fatal(err)
	}
	if _, err := pub.Share(s, "bug-reports"); err != nil {
		t.Fatal(err)
	}
	wantBothTargets(t, dbPath, ids, []int{0, 1}, []int{0, 1})
}

// The evaluator sees only the user's rules: shmem adds no built-in rule
// that could claim a moment one of them covers.
func TestEvaluatePromptHasOnlyUserRules(t *testing.T) {
	var prompt string
	l := promptLLM{out: "[]", prompt: &prompt}
	rules := []Rule{{Title: "team", Criteria: "work on the storage layer", Mode: ModeShare, Target: "team-notes"}}
	if _, err := Evaluate(l, testFacts(1), rules, nil, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "- \"team\": work on the storage layer (target: team-notes)\n") {
		t.Errorf("prompt lacks the user's rule:\n%s", prompt)
	}
	if strings.Contains(prompt, "- default:") {
		t.Errorf("prompt offers a built-in rule alongside the user's:\n%s", prompt)
	}
}

// A moment the user's share rule covers is auto-shared, not drafted under
// a rule the user never wrote.
func TestScanShareRuleIsTheOnlyRule(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 2)
	writeRules(t, root, `rules:
  - title: team
    criteria: work on the storage layer
    mode: share
    target: team-notes
`)
	var prompt string
	l := promptLLM{out: `[{"title": "Storage work", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false}]`, prompt: &prompt}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(prompt, "- default:") {
		t.Errorf("scan offered the evaluator a built-in rule:\n%s", prompt)
	}
	if got := autoSharedTargets(res); got["team-notes"] != 1 {
		t.Errorf("auto-shared %v, want one share to team-notes", got)
	}
}

// A rules file with no rules nominates nothing, without calling the LLM.
func TestScanWithNoRulesNominatesNothing(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 2)
	writeRules(t, root, "settings:\n  default-target: team-notes\nrules: []\n")
	var prompt string
	l := promptLLM{out: `[{"title": "Anything", "summary": "s", "rule": "x", "fact_indices": [0], "distill": false}]`, prompt: &prompt}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if prompt != "" {
		t.Error("evaluated with no rules")
	}
	if len(res.Nominations)+len(res.AutoShared) != 0 {
		t.Errorf("nominated with no rules: %+v", res)
	}
}

// A project's mode: share applies only through rules without a mode of
// their own; with none, the scan says the setting does nothing.
func TestScanWarnsOfInertShareProject(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 2)
	writeRules(t, root, `rules:
  - title: milestones
    criteria: something shipped
    mode: draft
projects:
  - project: proj
    mode: share
    target: team-notes
`)
	var prompt string
	res, err := Scan(root, dbPath, promptLLM{out: "[]", prompt: &prompt}, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], `project "proj" is set to mode: share`) {
		t.Errorf("warnings = %q", res.Warnings)
	}

	cfg := RulesConfig{
		Rules:    []Rule{{Title: "milestones", Criteria: "c", Mode: ModeDraft}},
		Projects: []ProjectRule{{Project: "proj", Mode: ModeShare, Rules: []Rule{{Title: "work", Criteria: "c"}}}},
	}
	if got := cfg.InertShareProjects(); len(got) != 0 {
		t.Errorf("a project with an unmarked rule is not inert: %v", got)
	}
}

// Sharing one of the facts a redacted or narrated nomination minted to
// ship (a stand-in, a narrated line) by its id resolves the nomination.
func TestResolveNominationByMintedFact(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := ib.Add(Item{ID: "n-1", Title: "t", SourceIDs: []string{"f1", "f2"}, ShipIDs: []string{"f1", "s2"}, Form: FormRedact, Target: "team-notes"}); !ok || err != nil {
		t.Fatalf("add: %v %v", ok, err)
	}
	ib.Close()

	ResolveNomination(root, "s2", Placement{FactIDs: []string{"s2"}, Target: "team-notes"}, "team-notes")

	ib, _ = Open(root)
	defer ib.Close()
	if it, _ := ib.Get("n-1"); it.Status != StatusShared || it.PlacedID != "s2" {
		t.Errorf("nomination is %s (placed %q), want shared, placed s2", it.Status, it.PlacedID)
	}
	// The share is on the private ledger with the nomination's title.
	ledger, err := shares.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	entries, _ := ledger.List(shares.Filter{Action: shares.ActionNominationShare})
	if len(entries) != 1 || entries[0].Selector != "n-1" || entries[0].Refs["title"] != "t" ||
		entries[0].Target != "team-notes" || !slices.Equal(entries[0].SourceIDs, []string{"s2"}) {
		t.Errorf("nomination-share entries = %+v", entries)
	}
}

// A narration of a span partly shared to its target narrates only the
// rest, and one of a span the target already holds is a duplicate:
// narrating what readers already have tells them the same thing twice.
func TestScanNarrationLeavesOutWhatTheTargetHolds(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, twoShareRules)
	l1 := scanLLM{nomination: `[{"title": "A", "summary": "s", "rule": "team", "fact_indices": [0, 1], "distill": false}]`}
	if _, err := Scan(root, dbPath, l1, time.Now().Add(-2*time.Hour), "", "dan", "test"); err != nil {
		t.Fatal(err)
	}

	again := scanLLM{nomination: `[{"title": "A again", "summary": "s", "rule": "team", "fact_indices": [1], "form": "narrate"}]`}
	res, err := Scan(root, dbPath, again, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !res.Empty() {
		t.Fatalf("narrating a fact the target already holds must be a no-op: %+v", res)
	}

	more := scanLLM{nomination: `[{"title": "A and more", "summary": "s", "rule": "team", "fact_indices": [0, 1, 2], "form": "narrate"}]`}
	res, err = Scan(root, dbPath, more, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.AutoShared) != 1 {
		t.Fatalf("want the new fact shared: %+v", res)
	}
	ib, _ := Open(root)
	items, _ := ib.List(StatusAutoShared)
	ib.Close()
	var got []string
	for _, it := range items {
		if it.Title != "A" {
			got = it.SourceIDs
		}
	}
	if !slices.Equal(got, []string{string(ids[2])}) {
		t.Fatalf("narration spans %v, want only the unshared fact %s", got, ids[2])
	}
}

// A nomination with no target says why on the item: its rule names
// none, or its span crosses projects.
func TestScanUnaimedNominationSaysWhy(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[{"title": "G", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "form": "raw"}]`}
	res, err := Scan(root, dbPath, l, time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Nominations) != 1 {
		t.Fatalf("want one nomination: %+v", res)
	}
	ib, _ := Open(root)
	it, _ := ib.Get(res.Nominations[0].ID)
	ib.Close()
	if it.Target != "" || !strings.Contains(it.Note, `no target: rule "gotchas" names none`) {
		t.Errorf("note = %q, want it to say the rule names no target", it.Note)
	}

	if got := unaimedWhy(RulesConfig{}, Nomination{Rule: "gotchas", CrossProject: true}); !strings.Contains(got, "spans more than one project") {
		t.Errorf("cross-project note = %q", got)
	}
}

// A shared item's whole span counts as shared to its target while any of
// it still is, so a record left out of what shipped isn't nominated there
// again; an item whose share was taken back covers nothing.
func TestCoverSettled(t *testing.T) {
	shared := map[string]map[string]string{"team": {"a": "a"}, "": {"a": "a"}}
	coverSettled(shared, []Item{
		{Target: "team", SourceIDs: []string{"a", "b"}},   // b was left out of what shipped
		{Target: "team", SourceIDs: []string{"c", "d"}},   // unshared since: nothing active
		{Target: "", SourceIDs: []string{"a", "e"}},       // unaimed: no target to cover
		{Target: "public", SourceIDs: []string{"a", "f"}}, // a isn't shared to public
	})
	for id, want := range map[string]bool{"b": true, "c": false, "d": false, "e": false, "f": false} {
		if _, got := shared["team"][id]; got != want {
			t.Errorf("team covers %s = %v, want %v", id, got, want)
		}
	}
	if len(shared["public"]) != 0 {
		t.Errorf("public covers %v, want nothing", shared["public"])
	}
}

// Nominations shared before shares were logged with their titles get
// the entry backfilled from staging, once: an aimed one with its target
// and what it shipped, an unaimed one with no target. One already
// logged, or not shared, gets none.
func TestBackfillShareTitles(t *testing.T) {
	root := t.TempDir()
	if n, err := BackfillShareTitles(root); n != 0 || err != nil {
		t.Fatalf("no staging: %d %v", n, err)
	}
	if _, err := os.Stat(Path(root)); err == nil {
		t.Error("backfill created a staging store where there was none")
	}
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []Item{
		{ID: "n-aimed", Title: "Aimed", Rule: "r", SourceIDs: []string{"a1", "a2"}, Target: "team-notes"},
		{ID: "n-unaimed", Title: "Unaimed", SourceIDs: []string{"u1", "u2"}},
		{ID: "n-logged", Title: "Logged", SourceIDs: []string{"l1"}, Target: "team-notes"},
		{ID: "n-edited", Title: "Edited", SourceIDs: []string{"e1", "e2"}, Target: "team-notes"},
		{ID: "n-pending", Title: "Pending", SourceIDs: []string{"p1"}},
	} {
		if ok, err := ib.Add(it); !ok || err != nil {
			t.Fatalf("add %s: %v %v", it.ID, ok, err)
		}
	}
	ib.SetStatus("n-aimed", StatusShared, "d1")
	ib.SetPlaced("n-aimed", "d1")
	ib.SetStatus("n-unaimed", StatusAutoShared, "")
	ib.SetStatus("n-edited", StatusShared, "")
	ib.SetPlaced("n-edited", "m1") // shared with edited content: one minted fact
	ib.Close()
	ResolveNomination(root, "n-logged", Placement{FactIDs: []string{"l1"}, Target: "team-notes"})

	for range 2 {
		if _, err := BackfillShareTitles(root); err != nil {
			t.Fatal(err)
		}
	}
	ledger, err := shares.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	entries, _ := ledger.List(shares.Filter{Action: shares.ActionNominationShare})
	got := map[string]shares.Entry{}
	for _, e := range entries {
		if _, dup := got[e.Selector]; dup {
			t.Errorf("%s logged twice", e.Selector)
		}
		got[e.Selector] = e
	}
	if len(got) != 4 {
		t.Fatalf("entries = %+v; want aimed, unaimed, edited and logged", entries)
	}
	if e := got["n-edited"]; !slices.Equal(e.SourceIDs, []string{"m1"}) {
		t.Errorf("edited = %+v; want only the minted fact it placed", e)
	}
	if e := got["n-aimed"]; e.Refs["title"] != "Aimed" || e.Target != "team-notes" || !slices.Equal(e.SourceIDs, []string{"d1"}) {
		t.Errorf("aimed = %+v; want its title, target and distilled fact", e)
	}
	if e := got["n-unaimed"]; e.Refs["title"] != "Unaimed" || e.Target != "" || !slices.Equal(e.SourceIDs, []string{"u1", "u2"}) {
		t.Errorf("unaimed = %+v; want its title and span, no target", e)
	}
	if e := got["n-logged"]; e.Note != "" {
		t.Errorf("an already-logged share was backfilled: %+v", e)
	}
}
