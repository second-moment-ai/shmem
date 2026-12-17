package staging

import (
	"database/sql"
	"errors"
	"fmt"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	_ "github.com/second-moment-ai/shmem/internal/sqlitedrv"

	"github.com/second-moment-ai/shmem/internal/types"
)

func TestAddListStatus(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()

	ok, err := d.Add(Item{Title: "t", Summary: "s", Rule: "default", SourceIDs: []string{"f1", "f2"}})
	if err != nil || !ok {
		t.Fatalf("add: %v %v", ok, err)
	}

	// Same fact span (any order) is deduped, not duplicated.
	ok, err = d.Add(Item{Title: "t2", Summary: "s2", Rule: "r", SourceIDs: []string{"f2", "f1"}})
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		t.Error("same span must dedup")
	}

	items, err := d.List(StatusStaged)
	if err != nil || len(items) != 1 {
		t.Fatalf("list: %v %d", err, len(items))
	}
	id := items[0].ID

	if err := d.SetStatus(id, StatusShared, "fact-x"); err != nil {
		t.Fatal(err)
	}
	got, err := d.Get(id)
	if err != nil || got.Status != StatusShared || got.DistilledID != "fact-x" {
		t.Errorf("status update: %+v %v", got, err)
	}
	if n, _ := d.StagedCount(); n != 0 {
		t.Errorf("pending count: %d", n)
	}

	if err := d.SetStatus("n-nope", StatusDiscarded, ""); err == nil {
		t.Error("missing item must error")
	}
}

func TestAddRequiresSources(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Add(Item{Title: "t"}); err == nil {
		t.Error("item without sources must be rejected")
	}
}

func TestRefreshState(t *testing.T) {
	root := t.TempDir()
	if !LastEval(root).IsZero() {
		t.Error("no state must mean zero time")
	}
	now := time.Now()
	if err := SetLastEval(root, now); err != nil {
		t.Fatal(err)
	}
	got := LastEval(root)
	if got.IsZero() || got.Sub(now.UTC()) > time.Second || now.UTC().Sub(got) > time.Second {
		t.Errorf("round-trip: %v vs %v", got, now)
	}
}

// scriptedLLM returns a canned Generate response.
type scriptedLLM struct{ out string }

func (s scriptedLLM) GenerateSummary([]string) (string, error)       { return "", nil }
func (s scriptedLLM) FindClosest(string, []string) (int, error)      { return 0, nil }
func (s scriptedLLM) FindRelevant(string, []string) ([]int, error)   { return nil, nil }
func (s scriptedLLM) SplitIntoGroups([]string, int) ([][]int, error) { return nil, nil }
func (s scriptedLLM) Generate(string) (string, error)                { return s.out, nil }
func (s scriptedLLM) CanGenerate() bool                              { return true }

func testFacts(n int) []types.Fact {
	facts := make([]types.Fact, n)
	for i := range facts {
		facts[i] = types.Fact{
			ID:        types.FactID(fmt.Sprintf("fact-%d", i)),
			Content:   fmt.Sprintf("content %d", i),
			Source:    types.SourceUser,
			Timestamp: time.Now(),
		}
	}
	return facts
}

func TestEvaluate(t *testing.T) {
	out := `Here you go:
[{"title": "Benchmark decision", "summary": "FTS5 won.", "rule": "default", "fact_indices": [0, 2]}]`
	rules := []Rule{{Title: "benchmarks", Criteria: "benchmark results"}}
	noms, err := Evaluate(scriptedLLM{out}, testFacts(3), rules, nil, []string{"Existing memory title"})
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 1 {
		t.Fatalf("nominations: %d", len(noms))
	}
	if noms[0].SourceIDs[0] != "fact-0" || noms[0].SourceIDs[1] != "fact-2" {
		t.Errorf("index resolution: %v", noms[0].SourceIDs)
	}
}

func TestEvaluateDropsHallucinatedIndices(t *testing.T) {
	out := `[{"title": "Ghost", "summary": "s", "rule": "r", "fact_indices": [99]}]`
	noms, err := Evaluate(scriptedLLM{out}, testFacts(2), nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(noms) != 0 {
		t.Errorf("hallucinated indices must drop the nomination: %v", noms)
	}
}

func TestEvaluateEmptyAnswer(t *testing.T) {
	noms, err := Evaluate(scriptedLLM{"[]"}, testFacts(2), nil, nil, nil)
	if err != nil || len(noms) != 0 {
		t.Errorf("empty nomination set: %v %v", noms, err)
	}
}

func TestEvaluateUnparseable(t *testing.T) {
	if _, err := Evaluate(scriptedLLM{"I decline to answer."}, testFacts(1), nil, nil, nil); !errors.Is(err, ErrUnreadable) {
		t.Errorf("unparseable output must be ErrUnreadable, not silently nominate nothing: %v", err)
	}
}

// The staging store stamps its schema version on a fresh open and
// refuses a store stamped by a newer shmem, mirroring the fact store and
// the shares ledger.
func TestStagingSchemaVersionGuard(t *testing.T) {
	root := t.TempDir()

	d, err := Open(root)
	if err != nil {
		t.Fatalf("open fresh: %v", err)
	}
	d.Close()

	// Staging is a table of the account database, whose schema version
	// is the fact store's.
	dbFile := filepath.Join(root, "db", "facts", "shmem.db")
	setUV := func(v int) {
		conn, err := sql.Open("sqlite", dbFile)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if _, err := conn.Exec(fmt.Sprintf("PRAGMA user_version = %d", v)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := os.Stat(Path(root)); err == nil {
		t.Error("a new staging store should not create staging.db")
	}

	setUV(store.CurrentSchemaVersion + 1)
	if _, err := Open(root); err == nil {
		t.Fatal("expected Open to refuse a newer-stamped store")
	} else if !contains(err.Error(), "newer version of shmem") {
		t.Fatalf("wrong refusal: %v", err)
	}
}

// legacySchema is staging.db's schema as releases before the account
// database wrote it: the same tables under their older names.
var legacySchema = legacyNames.Replace(schema)

// A pass an older release recorded as done in staging.db is still done
// once the nominations are in the database, and goes back with them on a
// revert.
func TestStagingPassesImportAndRevert(t *testing.T) {
	root := t.TempDir()
	conn, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(legacySchema + `PRAGMA user_version = 5;
		INSERT INTO items (id, created, span_hash, source_ids, target) VALUES ('n-old', '2026-01-01T00:00:00Z', 'h', '["a"]', 'eng');
		INSERT INTO passes (name, done) VALUES ('` + readNominationsPass + `', '2026-01-02T00:00:00Z');`); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	d, err := Open(root)
	if err != nil {
		t.Fatalf("open a v5 staging.db: %v", err)
	}
	done, err := d.passDone(readNominationsPass)
	d.Close()
	if err != nil || !done {
		t.Fatalf("pass done = %v, %v; want the imported pass", done, err)
	}

	loc := projects.LocationOf(root)
	if wrote, err := Revert(loc); err != nil || !wrote {
		t.Fatalf("revert = %v, %v", wrote, err)
	}
	conn, err = sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	var items, passes, version int
	if err := conn.QueryRow(`SELECT (SELECT count(*) FROM items), (SELECT count(*) FROM passes)`).Scan(&items, &passes); err != nil {
		t.Fatal(err)
	}
	conn.QueryRow(`PRAGMA user_version`).Scan(&version)
	if items != 1 || passes != 1 || version != legacySchemaVersion {
		t.Errorf("reverted staging.db: %d items, %d passes, version %d; want 1, 1, %d", items, passes, version, legacySchemaVersion)
	}
	acct, err := sql.Open("sqlite", loc.StoreFile())
	if err != nil {
		t.Fatal(err)
	}
	defer acct.Close()
	var left int
	if err := acct.QueryRow(`SELECT count(*) FROM sqlite_master WHERE name IN ('staging_items', 'staging_passes')`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Errorf("%d staging tables left in the database after a revert", left)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// A store from before ship_ids gains the v3 columns, and an item's ship
// ids, form, hide list and siblings round-trip.
func TestStagingShipIDs(t *testing.T) {
	root := t.TempDir()
	conn, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	// The v2 schema: the current one without the v3 columns.
	var lines []string
	for _, line := range strings.Split(legacySchema, "\n") {
		if strings.Contains(line, "ship_ids") || strings.Contains(line, "form ") || strings.Contains(line, "hide ") || strings.Contains(line, "siblings ") || strings.Contains(line, "narrated_why") || strings.Contains(line, "target_override") {
			continue
		}
		if strings.Contains(line, "placed_id") {
			line = "\tplaced_id  TEXT NOT NULL DEFAULT ''"
		}
		lines = append(lines, line)
	}
	old := strings.Join(lines, "\n")
	if strings.Contains(old, "ship_ids") {
		t.Fatal("test setup: the pre-v3 schema still has ship_ids")
	}
	if _, err := conn.Exec(old + "PRAGMA user_version = 2;"); err != nil {
		t.Fatal(err)
	}
	conn.Close()

	d, err := Open(root)
	if err != nil {
		t.Fatalf("open a v2 store: %v", err)
	}
	defer d.Close()
	if _, err := d.Add(Item{ID: "n-1", Title: "t", SourceIDs: []string{"a", "b"}, ShipIDs: []string{"a", "b2"}, Form: FormRedact, Hide: []string{"the client's name"},
		Siblings: []Sibling{{Rule: "eng", Target: "eng-team"}}}); err != nil {
		t.Fatal(err)
	}
	it, err := d.Get("n-1")
	if err != nil || !slices.Equal(it.ShipIDs, []string{"a", "b2"}) || !slices.Equal(it.Shipping(), it.ShipIDs) {
		t.Fatalf("ship ids = %v (%v), want [a b2]", it.ShipIDs, err)
	}
	if it.Form != FormRedact || !slices.Equal(it.Hide, []string{"the client's name"}) || !slices.Equal(it.Siblings, []Sibling{{Rule: "eng", Target: "eng-team"}}) {
		t.Fatalf("form %q, hide %q, siblings %v; want redact, the client's name, eng", it.Form, it.Hide, it.Siblings)
	}
	if err := d.UpdateSpanDistilled(Item{ID: "n-1", SourceIDs: []string{"a", "b"}, DistilledID: "d", Title: "t", Hide: []string{"x", "y"}}); err != nil {
		t.Fatal(err)
	}
	if it, _ := d.Get("n-1"); it.ShipIDs != nil || !slices.Equal(it.Shipping(), []string{"d"}) || !slices.Equal(it.Hide, []string{"x", "y"}) {
		t.Fatalf("after a narrated redraft: ship %v, shipping %v, hide %q; want none, the distilled fact, [x y]", it.ShipIDs, it.Shipping(), it.Hide)
	}
}

// Why a nomination is narrated is stored with it, and dropped when it
// ships otherwise.
func TestStagingNarratedWhy(t *testing.T) {
	d, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	if _, err := d.Add(Item{ID: "n-1", Title: "t", SourceIDs: []string{"a"}, ShipIDs: []string{"l1"}, Form: FormNarrate,
		NarratedWhy: narratedByEvaluator}); err != nil {
		t.Fatal(err)
	}
	it, err := d.Get("n-1")
	if err != nil || it.NarratedWhy != narratedByEvaluator {
		t.Fatalf("narrated_why = %q, %v", it.NarratedWhy, err)
	}
	it.Form, it.ShipIDs = FormRedact, []string{"a"}
	if err := d.UpdateSpanDistilled(it); err != nil {
		t.Fatal(err)
	}
	if it, _ := d.Get("n-1"); it.NarratedWhy != "" {
		t.Errorf("a redacted item kept narrated_why %q", it.NarratedWhy)
	}
}
