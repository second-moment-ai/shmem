package staging

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

func testPub(root, dbPath string) sharing.Publisher {
	return sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: "dan", ActorAgent: "test"}
}

func hasFact(t *testing.T, dbPath, id string) bool {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	f, err := memDB.Store.Get(types.FactID(id))
	return err == nil && f != nil
}

// A forgotten nomination leaves nothing a scan dedups against: the same
// facts are nominated again, where a re-scan of a pending one adds
// nothing and a discarded one stays turned down.
func TestForgetLetsAScanNominateAgain(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedScanFacts(t, dbPath, "proj", 3)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	l := scanLLM{nomination: `[{"title": "The gotcha", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "distill": false}]`}
	since := time.Now().Add(-2 * time.Hour)
	scan := func() ScanResult {
		t.Helper()
		res, err := Scan(root, dbPath, l, since, "", "dan", "test")
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	first := scan()
	if len(first.Nominations) != 1 {
		t.Fatalf("first scan: %+v", first)
	}
	// While it is pending, a re-scan folds into it and proposes nothing new.
	if again := scan(); len(again.Nominations) != 0 {
		t.Fatalf("a pending nomination must not be proposed twice: %+v", again)
	}

	res, err := Forget(testPub(root, dbPath), ForgetRequest{IDs: []string{first.Nominations[0].ID}})
	if err != nil || len(res.Forgotten) != 1 || res.Forgotten[0].Status != StatusStaged {
		t.Fatalf("forget: %+v %v", res, err)
	}
	second := scan()
	if len(second.Nominations) != 1 || second.Nominations[0].Facts != 2 || second.Nominations[0].ID == first.Nominations[0].ID {
		t.Fatalf("a forgotten span should be nominated afresh: %+v", second)
	}

	// Discarded, the span stays turned down...
	if err := Discard(root, second.Nominations[0].ID, "dan", "test"); err != nil {
		t.Fatal(err)
	}
	if again := scan(); len(again.Nominations)+len(again.Updated) != 0 {
		t.Fatalf("a discarded span must not come back: %+v", again)
	}
	// ...until the discard itself is forgotten.
	if _, err := Forget(testPub(root, dbPath), ForgetRequest{IDs: []string{second.Nominations[0].ID}}); err != nil {
		t.Fatal(err)
	}
	if third := scan(); len(third.Nominations) != 1 {
		t.Fatalf("forgetting a discard should let the span be nominated again: %+v", third)
	}

	// The source facts were never touched.
	for _, id := range ids {
		if !hasFact(t, dbPath, string(id)) {
			t.Errorf("source fact %s was deleted", id)
		}
	}
	// Each forget is on the private ledger, as a discard is.
	ledger, err := shares.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	entries, _ := ledger.List(shares.Filter{Action: shares.ActionNominationForget})
	if len(entries) != 2 || entries[0].Refs["title"] != "The gotcha" || len(entries[0].SourceIDs) != 2 {
		t.Errorf("ledger forget entries = %+v", entries)
	}
	was := []string{entries[0].Refs["was"], entries[1].Refs["was"]}
	slices.Sort(was)
	if !slices.Equal(was, []string{StatusDiscarded, StatusStaged}) {
		t.Errorf("ledger should say what each forgotten nomination was: %v", was)
	}
	log, err := testPub(root, dbPath).ShareLog("", time.Time{}, true)
	if err != nil {
		t.Fatal(err)
	}
	forgets := 0
	for _, e := range log {
		if e.Event == "forget" && e.Private {
			forgets++
		}
	}
	if forgets != 2 {
		t.Errorf("share log with private judgments shows %d forgets, want 2", forgets)
	}
}

// --all takes what awaits review and nothing else; with Discarded, the
// discards too. A shared nomination is never forgotten.
func TestForgetAllLeavesSharedAndDiscarded(t *testing.T) {
	root, dbPath := scanEnv(t)
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	add := func(id, status string, src ...string) {
		t.Helper()
		if ok, err := ib.Add(Item{ID: id, Title: id, Status: status, SourceIDs: src}); err != nil || !ok {
			t.Fatalf("add %s: %v %v", id, ok, err)
		}
	}
	add("n-staged1", StatusStaged, "a")
	add("n-staged2", StatusStaged, "b")
	add("n-discard", StatusDiscarded, "c")
	add("n-shared", StatusShared, "d")
	add("n-auto", StatusAutoShared, "e")
	ib.Close()
	pub := testPub(root, dbPath)
	left := func() []string {
		t.Helper()
		ib, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer ib.Close()
		items, _ := ib.List("")
		var out []string
		for _, it := range items {
			out = append(out, it.ID+":"+it.Status)
		}
		slices.Sort(out)
		return out
	}
	all := left()

	// A dry run names what would go and changes nothing.
	res, err := Forget(pub, ForgetRequest{All: true, DryRun: true})
	if err != nil || len(res.Forgotten) != 2 || !res.DryRun || !slices.Equal(left(), all) {
		t.Fatalf("dry run: %+v %v, left %v", res, err, left())
	}

	// A shared nomination can't be forgotten, and naming one fails the
	// whole call.
	for _, id := range []string{"n-shared", "n-auto"} {
		if _, err := Forget(pub, ForgetRequest{IDs: []string{"n-staged1", id}}); err == nil || !strings.Contains(err.Error(), "already shared") {
			t.Errorf("forget %s: err = %v, want a refusal", id, err)
		}
	}
	if _, err := Forget(pub, ForgetRequest{IDs: []string{"n-staged1", "n-nope"}}); err == nil {
		t.Error("an unknown id should fail the call")
	}
	if !slices.Equal(left(), all) {
		t.Fatalf("a refused forget changed staging: %v", left())
	}
	for _, bad := range []ForgetRequest{{}, {All: true, IDs: []string{"n-staged1"}}, {Discarded: true, IDs: []string{"n-discard"}}} {
		if _, err := Forget(pub, bad); err == nil {
			t.Errorf("Forget(%+v) should be refused", bad)
		}
	}

	res, err = Forget(pub, ForgetRequest{All: true})
	if err != nil || len(res.Forgotten) != 2 {
		t.Fatalf("forget all: %+v %v", res, err)
	}
	if want := []string{"n-auto:auto_shared", "n-discard:discarded", "n-shared:shared"}; !slices.Equal(left(), want) {
		t.Fatalf("after forget all: %v, want %v", left(), want)
	}
	if res, err = Forget(pub, ForgetRequest{All: true}); err != nil || len(res.Forgotten) != 0 {
		t.Fatalf("nothing left awaiting review: %+v %v", res, err)
	}

	res, err = Forget(pub, ForgetRequest{All: true, Discarded: true})
	if err != nil || len(res.Forgotten) != 1 || res.Forgotten[0].Status != StatusDiscarded {
		t.Fatalf("forget all with discarded: %+v %v", res, err)
	}
	if want := []string{"n-auto:auto_shared", "n-shared:shared"}; !slices.Equal(left(), want) {
		t.Fatalf("after forgetting discards: %v, want %v", left(), want)
	}
}

// The stand-ins a scan minted for a redacted nomination go with it; the
// originals stay, and the moment is redacted afresh when nominated again.
func TestForgetDeletesMintedFacts(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	l := newFormLLM(redactNom, hideAcme)
	since := time.Now().Add(-2 * time.Hour)
	res, err := Scan(root, dbPath, l, since, "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("scan: %+v %v", res, err)
	}
	before := standInsIn(t, dbPath)
	if len(before) != 1 {
		t.Fatalf("want one stand-in, got %v", before)
	}

	got, err := Forget(testPub(root, dbPath), ForgetRequest{All: true})
	if err != nil || len(got.Forgotten) != 1 || got.MintedDeleted != 1 || got.MintedKept != 0 || got.Warning != "" {
		t.Fatalf("forget: %+v %v", got, err)
	}
	if left := standInsIn(t, dbPath); len(left) != 0 {
		t.Errorf("stand-ins outlived their nomination: %v", left)
	}
	for _, id := range ids {
		if !hasFact(t, dbPath, string(id)) {
			t.Errorf("source fact %s was deleted", id)
		}
	}

	res, err = Scan(root, dbPath, l, since, "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("scan after forget: %+v %v", res, err)
	}
	if after := standInsIn(t, dbPath); len(after) != 1 {
		t.Errorf("want the moment redacted afresh, stand-ins: %v", after)
	}
}

// A minted fact that a shared space holds is left where it is, still
// shared: forget retracts nothing.
func TestForgetKeepsMintedFactsStillShared(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	res, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 {
		t.Fatalf("scan: %+v %v", res, err)
	}
	var standIn string
	for id := range standInsIn(t, dbPath) {
		standIn = id
	}
	const space = "alice/team" // another account's space is always a shared one
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := memDB.Store.AddMembership(types.FactID(standIn), space, "dan", time.Time{}); err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()

	// The dry run counts it as the real run will.
	plan, err := Forget(testPub(root, dbPath), ForgetRequest{All: true, DryRun: true})
	if err != nil || plan.MintedDeleted != 0 || plan.MintedKept != 1 {
		t.Fatalf("dry run: %+v %v", plan, err)
	}
	got, err := Forget(testPub(root, dbPath), ForgetRequest{All: true})
	if err != nil || len(got.Forgotten) != 1 || got.MintedDeleted != 0 || got.MintedKept != 1 {
		t.Fatalf("forget: %+v %v", got, err)
	}
	memDB, err = db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	ms, _ := memDB.Store.MembershipsOf(types.FactID(standIn))
	held := false
	for _, m := range ms {
		held = held || m.Project == space
	}
	if !held {
		t.Errorf("the shared stand-in was retracted or deleted: memberships %+v", ms)
	}
}

// A minted fact another nomination still names stays too.
func TestForgetKeepsMintedFactsAnotherNominationUses(t *testing.T) {
	root, dbPath := scanEnv(t)
	minted := seedContents(t, dbPath, "proj", "a narrated line")
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range []Item{
		{ID: "n-going", Title: "going", SourceIDs: []string{"a"}, ShipIDs: []string{string(minted[0])}, Form: FormNarrate},
		{ID: "n-shared", Title: "shared", SourceIDs: []string{"a", "b"}, ShipIDs: []string{string(minted[0])}, Form: FormNarrate, Status: StatusShared},
	} {
		if ok, err := ib.Add(it); err != nil || !ok {
			t.Fatalf("add %s: %v %v", it.ID, ok, err)
		}
	}
	ib.Close()

	got, err := Forget(testPub(root, dbPath), ForgetRequest{IDs: []string{"n-going"}})
	if err != nil || len(got.Forgotten) != 1 || got.MintedDeleted != 0 || got.MintedKept != 1 {
		t.Fatalf("forget: %+v %v", got, err)
	}
	if !hasFact(t, dbPath, string(minted[0])) {
		t.Error("a fact a shared nomination ships was deleted")
	}
}

// Stand-ins are minted into their source's project. When that project
// is shared with a group they still go with the nomination: being there
// is not a share of them, and left behind they would pile up with every
// forget and replay.
func TestForgetDeletesMintedFactsInASharedProject(t *testing.T) {
	root, dbPath := scanEnv(t)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	dir := filepath.Join(root, "projects", "proj")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := permissions.SaveProjectPermissions(dir, &permissions.ProjectPermissions{
		Owner:  "dan",
		Grants: []permissions.Grant{{Group: "dan/crew", Perms: permissions.PermRead}},
	}); err != nil {
		t.Fatal(err)
	}
	l := newFormLLM(redactNom, hideAcme)
	since := time.Now().Add(-2 * time.Hour)
	for round := range 2 {
		res, err := Scan(root, dbPath, l, since, "", "dan", "test")
		if err != nil || len(res.Nominations) != 1 {
			t.Fatalf("round %d scan: %+v %v", round, res, err)
		}
		if n := len(standInsIn(t, dbPath)); n != 1 {
			t.Fatalf("round %d: %d stand-ins, want 1", round, n)
		}
		plan, err := Forget(testPub(root, dbPath), ForgetRequest{All: true, DryRun: true})
		if err != nil || plan.MintedDeleted != 1 || plan.MintedKept != 0 {
			t.Fatalf("round %d dry run: %+v %v", round, plan, err)
		}
		got, err := Forget(testPub(root, dbPath), ForgetRequest{All: true})
		if err != nil || got.MintedDeleted != 1 || got.MintedKept != 0 || got.Warning != "" {
			t.Fatalf("round %d forget: %+v %v", round, got, err)
		}
		if left := standInsIn(t, dbPath); len(left) != 0 {
			t.Fatalf("round %d: stand-ins left in the shared project: %v", round, left)
		}
	}
	for _, id := range ids {
		if !hasFact(t, dbPath, string(id)) {
			t.Errorf("source fact %s was deleted", id)
		}
	}
}

// A nomination shared after Forget looked keeps its row: the removal
// checks again, and fails whole.
func TestRemoveRefusesAShareThatLandedMeanwhile(t *testing.T) {
	ib, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Close()
	for _, it := range []Item{{ID: "n-a", SourceIDs: []string{"a"}}, {ID: "n-b", SourceIDs: []string{"b"}}} {
		if ok, err := ib.Add(it); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if err := ib.SetStatus("n-b", StatusShared, ""); err != nil {
		t.Fatal(err)
	}
	if err := ib.Remove([]string{"n-a", "n-b"}); err == nil {
		t.Fatal("removing a shared nomination should fail")
	}
	if items, _ := ib.List(""); len(items) != 2 {
		t.Fatalf("a refused removal changed staging: %+v", items)
	}
	if err := ib.Remove([]string{"n-a"}); err != nil {
		t.Fatal(err)
	}
}
