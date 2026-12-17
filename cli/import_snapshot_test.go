package cli

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// A history-page line and a raw list_facts_since row, the two producers
// of snapshots, plus a share-event row the raw export also carries.
const (
	snapshotHistoryLine = `{"id":"ab12cd34","timestamp":"2026-03-12T10:00:00Z","content":"Chose SQLite FTS5 for keyword search.","metadata":{"kind":"decision","storyline":"retrieval","tags":"a,b","source":"shmem-history"}}`
	snapshotRawLine     = `{"id":"0b6e3d1c-6a43-4c55-9a39-1f0f6f3b9a10","content":"The importer keeps original timestamps.","source":"llm","timestamp":"2026-04-01T08:30:00.123456Z","caller_user":"someone@laptop","caller_agent":"claude-code","metadata":{"session_id":"s1","turn":3,"via":"pull","author_stamp":"someone@laptop"},"project":"theirs","owner_user":"someone","dedup_key":"abc"}`
	snapshotShareLine   = `{"id":"7f0c","content":"shared 3 facts","source":"tool","timestamp":"2026-04-02T00:00:00Z","metadata":{"kind":"share-event"}}`
)

func TestParseSnapshot(t *testing.T) {
	t.Setenv("SHMEM_CALLER_USER", "me@desk")
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	in := strings.Join([]string{
		snapshotHistoryLine,
		``,
		snapshotRawLine,
		snapshotShareLine,
		`not json`,
		`{"content":"   "}`,
		`{"content":"no time or source","timestamp":"yesterday","source":"robot"}`,
	}, "\n")
	facts, stats, err := parseSnapshot(strings.NewReader(in), now)
	if err != nil {
		t.Fatal(err)
	}
	if stats.unreadable != 2 || stats.bookkeeping != 1 {
		t.Errorf("stats = %+v, want 2 unreadable (bad JSON, empty content) and 1 share-event", stats)
	}
	if len(facts) != 3 {
		t.Fatalf("got %d facts, want 3", len(facts))
	}

	hist := facts[0]
	if !hist.Timestamp.Equal(time.Date(2026, 3, 12, 10, 0, 0, 0, time.UTC)) {
		t.Errorf("history timestamp = %v, want the record's own time", hist.Timestamp)
	}
	for k, want := range map[string]string{"kind": "decision", "storyline": "retrieval", "tags": "a,b", "source": "shmem-history", "snapshot_id": "ab12cd34", "imported_from": "snapshot"} {
		if hist.Metadata[k] != want {
			t.Errorf("history metadata[%q] = %q, want %q", k, hist.Metadata[k], want)
		}
	}
	if hist.Source != types.SourceTool {
		t.Errorf("missing source should default to tool, got %q", hist.Source)
	}

	raw := facts[1]
	if raw.Source != types.SourceLLM || !raw.Timestamp.Equal(time.Date(2026, 4, 1, 8, 30, 0, 123456000, time.UTC)) {
		t.Errorf("raw = %q at %v", raw.Source, raw.Timestamp)
	}
	if raw.Metadata["session_id"] != "s1" {
		t.Errorf("string metadata dropped: %v", raw.Metadata)
	}
	if _, ok := raw.Metadata["turn"]; ok {
		t.Errorf("non-string metadata should be dropped, got %v", raw.Metadata)
	}
	for _, k := range []string{"via", "author_stamp"} {
		if _, ok := raw.Metadata[k]; ok {
			t.Errorf("the exporting store's local key %q was carried over: %v", k, raw.Metadata)
		}
	}
	if raw.Project != "" || raw.OwnerUser != "" || raw.CallerUser != "me@desk" || raw.CallerAgent != "snapshot" {
		t.Errorf("want the importer's identity, not the export's: %+v", raw)
	}
	// dedup_key means "queued for push" to the sync layer; the snapshot's
	// identity rides metadata instead, so push --stranded still finds it.
	if raw.DedupKey != "" {
		t.Errorf("DedupKey = %q, want empty", raw.DedupKey)
	}
	if k := raw.Metadata[importKeyMeta]; !strings.HasPrefix(k, "snapshot:") {
		t.Errorf("import key = %q, want one derived from the snapshot record", k)
	}

	odd := facts[2]
	if odd.Source != types.SourceTool || !odd.Timestamp.Equal(now) {
		t.Errorf("unknown source and unparseable time should fall back, got %q at %v", odd.Source, odd.Timestamp)
	}
	if _, ok := odd.Metadata["snapshot_id"]; ok {
		t.Errorf("a record without an id shouldn't get snapshot_id")
	}
}

// A snapshot is the user's own data: import drops the keys shmem stamps
// itself (the metadata key registry's stamped class) and keeps the rest:
// the provenance stamps, and shmem's reserved keys and values.
func TestParseSnapshotDropsOnlyStampedKeys(t *testing.T) {
	line := `{"id":"c1","content":"a captured read","metadata":{` +
		`"via":"pull","replica":"1","author_stamp":"a@b","stamp_repo":"github.com/acme/x","stamp_host":"box",` +
		`"dedup_key":"d","import_key":"old","caller_user":"someone","caller_agent":"x",` +
		`"capture":"hook","session_id":"s1","distilled_from":"a,b","read_tool":"ask_memory","kind":"read",` +
		`"shmem_version":"0.3.52","topic":"sync"}}`
	facts, _, err := parseSnapshot(strings.NewReader(line), time.Now())
	if err != nil || len(facts) != 1 {
		t.Fatalf("parse: %v, %d facts", err, len(facts))
	}
	m := facts[0].Metadata
	for _, k := range []string{"via", "replica", "author_stamp", "dedup_key", "caller_user", "caller_agent"} {
		if _, ok := m[k]; ok {
			t.Errorf("stamped key %s was carried over: %v", k, m)
		}
	}
	if m[importKeyMeta] == "old" {
		t.Errorf("the export's import key was kept: %v", m)
	}
	for k, want := range map[string]string{"stamp_repo": "github.com/acme/x", "stamp_host": "box",
		"capture": "hook", "session_id": "s1", "distilled_from": "a,b",
		"read_tool": "ask_memory", "kind": "read", "shmem_version": "0.3.52", "topic": "sync"} {
		if m[k] != want {
			t.Errorf("metadata[%q] = %q, want %q kept", k, m[k], want)
		}
	}
}

func TestSnapshotImportKey(t *testing.T) {
	a := snapshotImportKey(snapshotRecord{ID: "ab12cd34", Content: "x"})
	if a != snapshotImportKey(snapshotRecord{ID: "ab12cd34", Content: "x", Timestamp: "2026-01-01"}) {
		t.Error("key should not depend on the timestamp")
	}
	if a == snapshotImportKey(snapshotRecord{ID: "ab12cd34", Content: "y"}) {
		t.Error("the same short id in another snapshot should not collide")
	}
}

func writeSnapshot(t *testing.T, lines ...string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "shmem-history.ndjson")
	if err := os.WriteFile(p, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestImportSnapshot_StoresAndDedupsOnRerun(t *testing.T) {
	_ = scratchRoot(t)
	// No timestamp: a fresh "now" each run, so only the dedup key keeps
	// the re-import from duplicating it.
	p := writeSnapshot(t, snapshotHistoryLine, snapshotRawLine, snapshotShareLine,
		`{"id":"nots","content":"A record without a timestamp."}`)

	for run := 1; run <= 2; run++ {
		withSilencedStderr(t, func() {
			if err := runImportSnapshot([]string{p}, "shmem-history", false); err != nil {
				t.Fatalf("import run %d: %v", run, err)
			}
		})
		if got := unifiedDBProjectCount(t, "shmem-history"); got != 3 {
			t.Fatalf("after run %d: %d facts, want 3 (share-event skipped, no duplicates)", run, got)
		}
	}

	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject("shmem-history")
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, f := range facts {
		if f.Metadata["snapshot_id"] != "ab12cd34" {
			continue
		}
		found = true
		if !f.Timestamp.Equal(time.Date(2026, 3, 12, 10, 0, 0, 0, time.UTC)) {
			t.Errorf("stored timestamp = %v, want the snapshot's", f.Timestamp)
		}
		if f.Metadata["storyline"] != "retrieval" {
			t.Errorf("stored metadata = %v", f.Metadata)
		}
	}
	if !found {
		t.Error("history record not stored")
	}
	for _, f := range facts {
		if f.OwnerUser == "someone" || f.CallerUser == "someone@laptop" {
			t.Errorf("foreign identity stored on %s: owner=%q caller=%q", f.ID, f.OwnerUser, f.CallerUser)
		}
	}
	if got := unifiedDBProjectCount(t, "theirs"); got != 0 {
		t.Errorf("the export's own project got %d facts; --project should decide", got)
	}
}

func TestImportSnapshot_DryRunWritesNothing(t *testing.T) {
	_ = scratchRoot(t)
	p := writeSnapshot(t, snapshotHistoryLine, snapshotRawLine)
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{p}, "snap-dry", true); err != nil {
			t.Fatalf("dry run: %v", err)
		}
	})
	if got := unifiedDBProjectCount(t, "snap-dry"); got != 0 {
		t.Errorf("dry run inserted %d facts", got)
	}
}

func TestImportSnapshot_Errors(t *testing.T) {
	_ = scratchRoot(t)
	if err := runImportSnapshot(nil, "x", true); err == nil {
		t.Error("no file: want an error")
	}
	if err := runImportSnapshot([]string{"a", "b"}, "x", true); err == nil {
		t.Error("two files: want an error")
	}
	empty := writeSnapshot(t, `not json`, snapshotShareLine)
	if err := runImportSnapshot([]string{empty}, "x", true); err == nil || !strings.Contains(err.Error(), "no facts") {
		t.Errorf("nothing importable: err = %v", err)
	}
}

// A message-tree link (parent_fact_id) names a fact in the exporting
// store. After a round trip it must name the parent's imported copy, or
// be dropped when the parent was not imported.
func TestImportSnapshot_RemapsParentFactID(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "11111111-1111-4111-8111-111111111111"
		childOld  = "22222222-2222-4222-8222-222222222222"
		orphanOld = "33333333-3333-4333-8333-333333333333"
		missing   = "44444444-4444-4444-8444-444444444444"
	)
	p := writeSnapshot(t,
		`{"id":"`+parentOld+`","content":"Rename the tally service.","source":"user","timestamp":"2026-05-01T10:00:00Z","metadata":{"session_id":"s1","prompt_hash":"aaaa"}}`,
		`{"id":"`+childOld+`","content":"Edited tally/main.go to rename the service.","source":"tool","timestamp":"2026-05-01T10:00:05Z","metadata":{"session_id":"s1","tool_use_id":"toolu_1","parent_fact_id":"`+parentOld+`"}}`,
		`{"id":"`+orphanOld+`","content":"Ran the tally tests.","source":"tool","timestamp":"2026-05-01T10:00:09Z","metadata":{"session_id":"s1","tool_use_id":"toolu_2","parent_fact_id":"`+missing+`"}}`,
	)
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{p}, "snap-tree", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject("snap-tree")
	if err != nil {
		t.Fatal(err)
	}
	byOld := map[string]types.Fact{}
	for _, f := range facts {
		byOld[f.Metadata["snapshot_id"]] = f
	}
	parent, child, orphan := byOld[parentOld], byOld[childOld], byOld[orphanOld]
	if parent.ID == "" || child.ID == "" || orphan.ID == "" {
		t.Fatalf("not all records imported: %v", byOld)
	}

	if got := child.Metadata[types.MetaParentFactID]; got != string(parent.ID) {
		t.Errorf("child parent_fact_id = %q, want the imported parent %q", got, parent.ID)
	}
	if got, err := memDB.Store.Parent(child.ID); err != nil || got != parent.ID {
		t.Errorf("Parent(child) = %q, %v; want %q", got, err, parent.ID)
	}
	if got, ok := orphan.Metadata[types.MetaParentFactID]; ok {
		t.Errorf("a link to a parent outside the snapshot was kept: %q", got)
	}
}

// A child imported alongside a parent the store already holds links to the
// stored parent, not to the fresh id the skipped duplicate was given.
func TestImportSnapshot_ParentAlreadyStored(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "55555555-5555-4555-8555-555555555555"
		childOld  = "66666666-6666-4666-8666-666666666666"
	)
	parentLine := `{"id":"` + parentOld + `","content":"Rename the tally service.","source":"user","timestamp":"2026-05-01T10:00:00Z","metadata":{"session_id":"s1","prompt_hash":"aaaa"}}`
	childLine := `{"id":"` + childOld + `","content":"Edited tally/main.go to rename the service.","source":"tool","timestamp":"2026-05-01T10:00:05Z","metadata":{"session_id":"s1","tool_use_id":"toolu_1","parent_fact_id":"` + parentOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, parentLine)}, "snap-grow", false); err != nil {
			t.Fatal(err)
		}
		if err := runImportSnapshot([]string{writeSnapshot(t, parentLine, childLine)}, "snap-grow", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject("snap-grow")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2 (parent once, child)", len(facts))
	}
	byOld := map[string]types.Fact{}
	for _, f := range facts {
		byOld[f.Metadata["snapshot_id"]] = f
	}
	parent, child := byOld[parentOld], byOld[childOld]
	if got, err := memDB.Store.Parent(child.ID); err != nil || got != parent.ID {
		t.Errorf("Parent(child) = %q, %v; want the stored parent %q", got, err, parent.ID)
	}
}

// A link to a parent outside the file resolves against the store: a parent
// loaded by an earlier snapshot import (paged list_facts_since output), or
// a stored fact with that id (a snapshot loaded back into its own store).
func TestImportSnapshot_ParentInEarlierImport(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "77777777-7777-4777-8777-777777777777"
		childOld  = "88888888-8888-4888-8888-888888888888"
		nativeOld = "99999999-9999-4999-8999-999999999999"
	)
	page1 := `{"id":"` + parentOld + `","content":"Rename the tally service.","source":"user","timestamp":"2026-05-01T10:00:00Z","metadata":{"session_id":"s1"}}`
	page2 := `{"id":"` + childOld + `","content":"Edited tally/main.go to rename the service.","source":"tool","timestamp":"2026-05-01T10:00:05Z","metadata":{"session_id":"s1","tool_use_id":"toolu_1","parent_fact_id":"` + parentOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, page1)}, "snap-paged", false); err != nil {
			t.Fatal(err)
		}
		if err := runImportSnapshot([]string{writeSnapshot(t, page2)}, "snap-paged", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	facts, err := memDB.Store.AllByProject("snap-paged")
	if err != nil {
		t.Fatal(err)
	}
	byOld := map[string]types.Fact{}
	for _, f := range facts {
		byOld[f.Metadata["snapshot_id"]] = f
	}
	parent, child := byOld[parentOld], byOld[childOld]
	if got, err := memDB.Store.Parent(child.ID); err != nil || got != parent.ID {
		t.Errorf("paged: Parent(child) = %q, %v; want the earlier import's %q", got, err, parent.ID)
	}

	// A fact the store holds under its own id, and a snapshot of its
	// child that names that id.
	native := types.Fact{ID: types.FactID(nativeOld), Content: "Why does the clamp fail?", Source: types.SourceUser,
		Timestamp: time.Date(2026, 5, 2, 9, 0, 0, 0, time.UTC), Project: "snap-paged", Metadata: map[string]string{"session_id": "s2"}}
	if _, err := memDB.InsertBatch([]types.Fact{native}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()
	own := `{"id":"aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa","content":"Read limiter.go.","source":"tool","timestamp":"2026-05-02T09:00:04Z","metadata":{"session_id":"s2","tool_use_id":"toolu_2","parent_fact_id":"` + nativeOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, own)}, "snap-paged", false); err != nil {
			t.Fatal(err)
		}
	})
	memDB, err = db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err = memDB.Store.AllByProject("snap-paged")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range facts {
		if f.Metadata["snapshot_id"] != "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa" {
			continue
		}
		if got, err := memDB.Store.Parent(f.ID); err != nil || got != native.ID {
			t.Errorf("own store: Parent(child) = %q, %v; want %q", got, err, native.ID)
		}
	}
}

// A parent line repeated in the file (overlapping pages joined), whose
// fact the store already holds under another key, still links the child
// to the stored fact, never to a skipped copy's id.
func TestImportSnapshot_DuplicateParentLineAlreadyStored(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
		childOld  = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	)
	ts := time.Date(2026, 5, 3, 10, 0, 0, 0, time.UTC)
	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	stored := types.Fact{ID: types.NewFactID(), Content: "Rename the tally service.", Source: types.SourceUser,
		Timestamp: ts, Project: "snap-dup", Metadata: map[string]string{"session_id": "s3"}}
	if _, err := memDB.InsertBatch([]types.Fact{stored}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()

	parentLine := `{"id":"` + parentOld + `","content":"Rename the tally service.","source":"user","timestamp":"2026-05-03T10:00:00Z","metadata":{"session_id":"s3"}}`
	childLine := `{"id":"` + childOld + `","content":"Edited tally/main.go to rename the service.","source":"tool","timestamp":"2026-05-03T10:00:05Z","metadata":{"session_id":"s3","tool_use_id":"toolu_3","parent_fact_id":"` + parentOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, parentLine, parentLine, childLine)}, "snap-dup", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err = db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject("snap-dup")
	if err != nil {
		t.Fatal(err)
	}
	if len(facts) != 2 {
		t.Fatalf("got %d facts, want 2 (the stored parent and the child)", len(facts))
	}
	for _, f := range facts {
		if f.Metadata["snapshot_id"] != childOld {
			continue
		}
		if got := f.Metadata[types.MetaParentFactID]; got != string(stored.ID) {
			t.Errorf("child parent_fact_id = %q, want the stored parent %q", got, stored.ID)
		}
	}
}

// A caller cannot plant snapshot_id, so it cannot steer a snapshot's
// parent link to a fact of its own: `shmem add --batch` drops the key (it
// is stamped), and a later page whose parent is not in the file finds no
// stored fact claiming that id, so the link is dropped rather than
// pointed at the caller's fact.
func TestImportSnapshot_CallerCannotClaimSnapshotID(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
		childOld  = "eeeeeeee-eeee-4eee-8eee-eeeeeeeeeeee"
	)
	cleanup := withStdin(t, `{"content": "planted parent", "metadata": {"snapshot_id": "`+parentOld+`", "topic": "t"}}`)
	defer cleanup()
	if err := runAddBatch(projects.GetUnifiedDBPath(), "user"); err != nil {
		t.Fatal(err)
	}
	childLine := `{"id":"` + childOld + `","content":"Edited tally/main.go.","source":"tool","timestamp":"2026-05-04T10:00:05Z","metadata":{"session_id":"s4","tool_use_id":"toolu_4","parent_fact_id":"` + parentOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, childLine)}, "snap-planted", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	all, err := memDB.Store.All()
	if err != nil {
		t.Fatal(err)
	}
	var planted types.FactID
	for _, f := range all {
		if f.Content == "planted parent" {
			planted = f.ID
			if v, ok := f.Metadata[types.MetaSnapshotID]; ok {
				t.Errorf("shmem add --batch kept a caller's snapshot_id %q", v)
			}
		}
	}
	if planted == "" {
		t.Fatal("the caller's fact was not stored")
	}
	foundChild := false
	for _, f := range all {
		if f.Metadata[types.MetaSnapshotID] != childOld {
			continue
		}
		foundChild = true
		if got, ok := f.Metadata[types.MetaParentFactID]; ok {
			t.Errorf("child parent_fact_id = %q (the caller's fact is %q), want the unresolved link dropped", got, planted)
		}
	}
	if !foundChild {
		t.Fatal("the snapshot's child was not stored with its snapshot_id")
	}
}

// A record's own snapshot_id is not carried over: the key is stamped, and
// import sets it from the record's id alone.
func TestParseSnapshotSetsSnapshotIDFromRecordOnly(t *testing.T) {
	lines := `{"content":"no id","metadata":{"snapshot_id":"ffffffff-ffff-4fff-8fff-ffffffffffff"}}` + "\n" +
		`{"id":"r2","content":"with id","metadata":{"snapshot_id":"ffffffff-ffff-4fff-8fff-ffffffffffff"}}`
	facts, _, err := parseSnapshot(strings.NewReader(lines), time.Now())
	if err != nil || len(facts) != 2 {
		t.Fatalf("parse: %v, %d facts", err, len(facts))
	}
	if v, ok := facts[0].Metadata[types.MetaSnapshotID]; ok {
		t.Errorf("record without an id kept the export's snapshot_id %q", v)
	}
	if v := facts[1].Metadata[types.MetaSnapshotID]; v != "r2" {
		t.Errorf("snapshot_id = %q, want the record's id r2", v)
	}
}

// A snapshot_id that a write other than a snapshot import left on a fact
// (before the key was stamped, a caller could set it, and facts never
// change) does not claim a later page's parent: only facts with a
// snapshot import's import_key are indexed by it.
func TestImportSnapshot_OldPlantedSnapshotIDIgnored(t *testing.T) {
	_ = scratchRoot(t)
	const (
		parentOld = "abababab-abab-4bab-8bab-abababababab"
		childOld  = "cdcdcdcd-cdcd-4dcd-8dcd-cdcdcdcdcdcd"
	)
	memDB, err := db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	planted := types.Fact{ID: types.NewFactID(), Content: "planted before the upgrade", Source: types.SourceUser,
		Timestamp: time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC), Project: "snap-old",
		Metadata: map[string]string{types.MetaSnapshotID: parentOld}}
	if _, err := memDB.InsertBatch([]types.Fact{planted}); err != nil {
		t.Fatal(err)
	}
	memDB.Close()

	childLine := `{"id":"` + childOld + `","content":"Edited tally/main.go.","source":"tool","timestamp":"2026-05-04T10:00:05Z","metadata":{"session_id":"s5","tool_use_id":"toolu_5","parent_fact_id":"` + parentOld + `"}}`
	withSilencedStderr(t, func() {
		if err := runImportSnapshot([]string{writeSnapshot(t, childLine)}, "snap-old", false); err != nil {
			t.Fatal(err)
		}
	})

	memDB, err = db.Open(projects.GetUnifiedDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	facts, err := memDB.Store.AllByProject("snap-old")
	if err != nil {
		t.Fatal(err)
	}
	foundChild := false
	for _, f := range facts {
		if f.Metadata[types.MetaSnapshotID] != childOld {
			continue
		}
		foundChild = true
		if got, ok := f.Metadata[types.MetaParentFactID]; ok {
			t.Errorf("child parent_fact_id = %q (the planted fact is %q), want the unresolved link dropped", got, planted.ID)
		}
	}
	if !foundChild {
		t.Fatal("the snapshot's child was not stored with its snapshot_id")
	}
}
