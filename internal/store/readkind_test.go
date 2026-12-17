package store

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// readKindFacts are captures from before reads were labelled, or from a
// development build that labelled them under the label's earlier key
// (oldReadKey): which are reads, and the metadata each was written with.
var readKindFacts = []struct {
	id, content string
	meta        map[string]string
	read        bool // labelled by the backfill
	// raw, when set, replaces the metadata column as stored, for
	// metadata no write produces today: empty, or not a JSON object.
	raw *string
}{
	{"mcp-ask", "[mcp__shmem__ask_memory] {\"question\":\"what did we decide?\"}\nWe decided to ship.", map[string]string{"session_id": "S"}, true, nil},
	{"mcp-recall", "[mcp__abc123__recall_memory] {\"query\":\"deploy\"}\n[1] a fact", nil, true, nil},
	{"gateway", "[shmem_ask_memory] {\"question\":\"q\"}\nanswer", map[string]string{}, true, nil},
	{"bash-query", "[Bash] cd sub && shmem query deploy\n[1] a fact about deploys", map[string]string{"session_id": "S"}, true, nil},
	{"bash-exe", "[Bash] C:\\tools\\SHMEM.EXE ask \"why\"\nbecause", nil, true, nil},
	// Stored prose that starts with the command is a note about shmem:
	// the hook skipped typed commands before reads were labelled.
	{"prose", "shmem ask what is the plan", nil, false, nil},
	// A user's own kind is theirs: the label does not replace it.
	{"user-kind", "[mcp__shmem__ask_memory] {\"question\":\"q\"}\na", map[string]string{"kind": "note"}, false, nil},
	// Cline records an MCP call by server and tool, with no bracket after
	// the tool, and the server need not be named shmem.
	{"cline-mcp", "[use_mcp_tool] memory/ask_memory", nil, true, nil},
	// Not reads.
	{"bash-grep", "[Bash] grep -rn shmem src\nsrc/a.go: shmem ask", nil, false, nil},
	{"mention", "we should make shmem ask faster", nil, false, nil},
	{"other-tool", "[mcp__shmem__add_memory] {\"content\":\"x\"}", nil, false, nil},
	{"plain", "the deploy runs on Fridays", map[string]string{"session_id": "S"}, false, nil},
	// Labelled by a development build under the earlier key: a read
	// whatever the content (a typed `shmem ask` the hook labelled, a
	// gateway read), and the earlier key is taken off.
	{"old-typed", "shmem ask what is the deploy plan", map[string]string{oldReadKey: "read", "read_tool": "shmem ask"}, true, nil},
	{"old-mcp", "[mcp__shmem__recall_memory] {\"query\":\"q\"}", map[string]string{oldReadKey: "read", "session_id": "S"}, true, nil},
	// The earlier key beside a caller's kind: the kind is kept, so the
	// fact is not a read, and the earlier key goes. It is what a write of
	// the same fact gives today (readfact.LabelCapture): only a caller
	// sets kind, never a capture, so the caller's word on what the fact
	// is stands, as it does for a read capture given a kind.
	{"old-user-kind", "shmem ask about the reading list", map[string]string{oldReadKey: "read", "kind": "note"}, false, nil},
	// Another value of the earlier key was never shmem's label.
	{"old-other", "notes on shmem", map[string]string{oldReadKey: "note"}, false, nil},
	// Metadata that is empty, or set but not a JSON object, in the same
	// batch as the reads: it must not fail the batch. An empty one gets
	// the label; one that is not an object is left as it was.
	{"empty-meta", "[mcp__shmem__ask_memory] {\"question\":\"e\"}\ne", nil, true, ptr("")},
	{"bad-meta", "[mcp__shmem__ask_memory] {\"question\":\"b\"}\nb", nil, false, ptr("not json")},
	{"array-meta", "[mcp__shmem__recall_memory] {}\nr", nil, false, ptr(`["shmem_kind","read"]`)},
	{"bad-meta-plain", "the deploy runs on Mondays", nil, false, ptr("{oops")},
}

func ptr(s string) *string { return &s }

// oldLabelGone reports whether the backfill took the earlier key off
// fact f, as it should whenever it held the label: want is the metadata
// the fact was written with.
func oldLabelGone(want, got map[string]string) bool {
	if want[oldReadKey] != readfact.Kind {
		return got[oldReadKey] == want[oldReadKey]
	}
	_, ok := got[oldReadKey]
	return !ok
}

// unlabelReads takes the read label the writes put on off every fact in
// s; a kind with any other value stays.
func unlabelReads(t *testing.T, s *FactStore) {
	t.Helper()
	if _, err := s.db.Exec(`UPDATE facts SET metadata = NULLIF(json_remove(metadata, '$."` + readfact.Key + `"'), '{}')
		WHERE ` + fmt.Sprintf(readKindSQL, "facts")); err != nil {
		t.Fatal(err)
	}
}

// rescheduleReadKind closes s and makes the next open of dir run the
// read-label backfill again, as on a store from before it existed: it
// takes off the labels the writes put on, then forgets the backfill.
func rescheduleReadKind(t *testing.T, s *FactStore) {
	t.Helper()
	unlabelReads(t, s)
	var labelled int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM facts WHERE ` + fmt.Sprintf(readKindSQL, "facts")).Scan(&labelled); err != nil || labelled != 0 {
		t.Fatalf("%d facts still labelled after stripping (%v)", labelled, err)
	}
	if _, err := s.db.Exec(`DROP TABLE ` + readKindResumeTable); err != nil {
		t.Fatal(err)
	}
	s.Close()
}

func storeWithUnlabelledReads(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	for i, f := range readKindFacts {
		if err := s.Add(types.Fact{ID: types.FactID(f.id), Content: f.content, Source: types.SourceTool,
			Timestamp: sessionBase.Add(time.Duration(i) * time.Minute), Metadata: f.meta}); err != nil {
			t.Fatal(err)
		}
		raw := f.raw
		if raw == nil && f.meta[oldReadKey] != "" {
			// Stored as a development build wrote it, past the
			// write's own labelling (readfact.LabelCapture).
			b, err := json.Marshal(f.meta)
			if err != nil {
				t.Fatal(err)
			}
			raw = ptr(string(b))
		}
		if raw != nil {
			if _, err := s.db.Exec(`UPDATE facts SET metadata = ? WHERE id = ?`, *raw, f.id); err != nil {
				t.Fatal(err)
			}
		}
	}
	rescheduleReadKind(t, s)
	return dir
}

func readKindPending(t *testing.T, s *FactStore) bool {
	t.Helper()
	pending, err := backfillPending(s.db, readKindResumeTable)
	if err != nil {
		t.Fatal(err)
	}
	return pending
}

// The open after an upgrade labels earlier reads, MCP and shell alike,
// moves the label off its earlier key, and leaves every other fact as it
// was. The rest of a fact's metadata, a user's kind included, survives,
// a read stays findable by keyword, and the backfill is recorded as done.
func TestReadKindBackfill_LabelsReads(t *testing.T) {
	dir := storeWithUnlabelledReads(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, want := range readKindFacts {
		f, err := s.Get(types.FactID(want.id))
		if err != nil || f == nil {
			t.Fatalf("get %s: %v", want.id, err)
		}
		if got := readfact.IsRead(f.Metadata); got != want.read {
			t.Errorf("%s: labelled read = %v, want %v (metadata %v)", want.id, got, want.read, f.Metadata)
		}
		for k, v := range want.meta {
			if k != oldReadKey && f.Metadata[k] != v {
				t.Errorf("%s: metadata %s = %q, want %q kept", want.id, k, f.Metadata[k], v)
			}
		}
		if !oldLabelGone(want.meta, f.Metadata) {
			t.Errorf("%s: metadata %v, want the earlier key off only where it held the label", want.id, f.Metadata)
		}
		if f.Content != want.content {
			t.Errorf("%s: content changed", want.id)
		}
		if want.raw != nil && !want.read {
			var stored string
			if err := s.db.QueryRow(`SELECT IFNULL(metadata, '') FROM facts WHERE id = ?`, want.id).Scan(&stored); err != nil {
				t.Fatal(err)
			}
			if stored != *want.raw {
				t.Errorf("%s: metadata %q became %q, want it left as it was", want.id, *want.raw, stored)
			}
		}
	}
	if readKindPending(t, s) {
		t.Error("backfill still pending after a small store's open")
	}
	hits, err := s.KeywordSearch("decided", 10)
	if err != nil || len(hits) != 1 || hits[0].ID != "mcp-ask" {
		t.Errorf("keyword search for a labelled read = %v, %v; want it found", hits, err)
	}
	if _, err := s.db.Exec(`INSERT INTO facts_fts(facts_fts) VALUES('integrity-check')`); err != nil {
		t.Errorf("full-text index after the backfill: %v", err)
	}
	if got := sessionRows(t, s); !strings.Contains(strings.Join(got, ","), "mcp-ask") ||
		!strings.Contains(strings.Join(got, ","), "bash-query") {
		t.Errorf("session rows after labelling = %v, want the labelled reads kept", got)
	}
}

// Done is done: a later open does not run it again, so a read-looking fact
// written after it (by an older binary, say) is not relabelled, and facts
// already labelled are untouched.
func TestReadKindBackfill_RunsOnce(t *testing.T) {
	dir := storeWithUnlabelledReads(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	var before string
	if err := s.db.QueryRow(`SELECT group_concat(id || metadata, '|') FROM facts`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(types.Fact{ID: "late", Content: "[mcp__shmem__ask_memory] {}\nx", Source: types.SourceTool,
		Timestamp: sessionBase.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	s.Close()

	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var after string
	if err := s.db.QueryRow(`SELECT group_concat(id || metadata, '|') FROM facts WHERE id != 'late'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("a second open changed metadata:\nbefore %s\nafter  %s", before, after)
	}
	// A read written after the backfill is labelled by the write itself.
	f, _ := s.Get("late")
	if f == nil || !readfact.IsRead(f.Metadata) {
		t.Errorf("a read written after the backfill was not labelled at the write: %v", f)
	}
}

// A fact labelled under the earlier key that arrives after the store's
// relabel has run (synced in or replicated from a machine still on a
// development build) is labelled by the write itself, through Add and
// AddBatch alike, whatever its content: a typed `shmem ask` is no read
// capture by content. The earlier key goes, and a caller's kind is kept
// as at the backfill.
func TestReadKind_EarlierLabelAtTheWrite(t *testing.T) {
	s := newTestStore(t)
	if readKindPending(t, s) {
		t.Fatal("a new store's backfill is pending")
	}
	typed := "shmem ask what is the deploy plan"
	if readfact.IsReadCapture(typed) {
		t.Fatal("the typed read is a read capture by content: the test proves nothing")
	}
	old := func() map[string]string {
		return map[string]string{oldReadKey: readfact.Kind, "read_tool": "shmem ask", "session_id": "S"}
	}
	if err := s.Add(types.Fact{ID: "one", Content: typed, Source: types.SourceTool,
		Timestamp: sessionBase, Metadata: old()}); err != nil {
		t.Fatal(err)
	}
	if err := s.AddBatch([]types.Fact{
		{ID: "batch", Content: typed, Source: types.SourceTool, Timestamp: sessionBase.Add(time.Minute), Metadata: old()},
		{ID: "batch-kind", Content: typed, Source: types.SourceTool, Timestamp: sessionBase.Add(2 * time.Minute),
			Metadata: map[string]string{oldReadKey: readfact.Kind, "kind": "note"}},
		{ID: "batch-other", Content: "notes on shmem", Source: types.SourceTool, Timestamp: sessionBase.Add(3 * time.Minute),
			Metadata: map[string]string{oldReadKey: "note"}},
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		id   string
		read bool
		kept map[string]string
	}{
		{"one", true, map[string]string{"read_tool": "shmem ask", "session_id": "S"}},
		{"batch", true, map[string]string{"read_tool": "shmem ask", "session_id": "S"}},
		{"batch-kind", false, map[string]string{"kind": "note"}},
		{"batch-other", false, map[string]string{oldReadKey: "note"}},
	} {
		f, err := s.Get(types.FactID(c.id))
		if err != nil || f == nil {
			t.Fatalf("get %s: %v", c.id, err)
		}
		if readfact.IsRead(f.Metadata) != c.read || readfact.Shareable(f.Metadata) == c.read {
			t.Errorf("%s: metadata %v, want read=%v and shareable=%v", c.id, f.Metadata, c.read, !c.read)
		}
		for k, v := range c.kept {
			if f.Metadata[k] != v {
				t.Errorf("%s: metadata %v, want %s=%q kept", c.id, f.Metadata, k, v)
			}
		}
		if c.kept[oldReadKey] == "" {
			if _, ok := f.Metadata[oldReadKey]; ok {
				t.Errorf("%s: metadata %v, want the earlier label off", c.id, f.Metadata)
			}
		}
	}
	reads, err := s.ReadFactIDs([]types.FactID{"one", "batch", "batch-kind", "batch-other"})
	if err != nil || len(reads) != 2 || !reads["one"] || !reads["batch"] {
		t.Errorf("ReadFactIDs = %v, %v; want one and batch", reads, err)
	}
}

// interruptReadKind makes s look like a store whose read-label backfill
// stopped after the fact with id mid (a busy store, a crash): every fact
// holds the metadata it was written with, earlier labels and metadata
// that is not a JSON object included, and
// the resume point is mid's rowid.
func interruptReadKind(t *testing.T, s *FactStore, mid string) {
	t.Helper()
	for _, f := range readKindFacts {
		var meta any
		if f.raw != nil {
			meta = *f.raw
		} else if f.meta != nil {
			b, err := json.Marshal(f.meta)
			if err != nil {
				t.Fatal(err)
			}
			meta = string(b)
		}
		if _, err := s.db.Exec(`UPDATE facts SET metadata = ? WHERE id = ?`, meta, f.id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.db.Exec(`INSERT INTO `+readKindResumeTable+`(done_rid) SELECT rowid FROM facts WHERE id = ?`, mid); err != nil {
		t.Fatal(err)
	}
}

// checkLabelledAfter checks that the reads after the fact with id mid
// are labelled and nothing up to it is.
func checkLabelledAfter(t *testing.T, s *FactStore, mid string) {
	t.Helper()
	after := false
	for _, f := range readKindFacts {
		got, err := s.Get(types.FactID(f.id))
		if err != nil || got == nil {
			t.Fatalf("get %s: %v", f.id, err)
		}
		if want := after && f.read; readfact.IsRead(got.Metadata) != want {
			t.Errorf("%s: labelled = %v, want %v", f.id, !want, want)
		}
		if f.id == mid {
			after = true
		}
	}
}

// An open resumes an interrupted backfill from its resume point and
// runs it to the end.
func TestReadKindBackfill_ResumesToTheEnd(t *testing.T) {
	dir := storeWithUnlabelledReads(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	interruptReadKind(t, s, "gateway")
	s.Close()
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if readKindPending(t, s) {
		t.Fatal("an open left the read-label backfill unfinished")
	}
	checkLabelledAfter(t, s, "gateway")
}

// The idle drain (metaBackfillStep, run by the ranking build and
// FinishSessionBackfill) finishes an interrupted read-label backfill too.
func TestReadKindBackfill_FinishedByDrain(t *testing.T) {
	dir := storeWithUnlabelledReads(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	interruptReadKind(t, s, "gateway")
	if pending, err := backfillPending(s.db, readKindResumeTable); err != nil || !pending {
		t.Fatalf("backfill pending = %v, %v; want pending", pending, err)
	}
	done, err := s.FinishSessionBackfill(t.Context(), time.Second, nil)
	if err != nil || !done {
		t.Fatalf("FinishSessionBackfill = %v, %v", done, err)
	}
	if readKindPending(t, s) {
		t.Error("read-label backfill still pending after the drain")
	}
	checkLabelledAfter(t, s, "gateway")
}

// A reader in another account is told a project's size without its reads.
func TestSharedMembershipCount_LeavesOutReads(t *testing.T) {
	s := newTestStore(t)
	for i, id := range []string{"r", "m"} {
		meta := map[string]string{}
		if id == "r" {
			meta = readfact.Label(meta)
		}
		if err := s.Add(types.Fact{ID: types.FactID(id), Content: id, Source: types.SourceUser,
			Timestamp: sessionBase.Add(time.Duration(i) * time.Minute), Metadata: meta}); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AddMembership(types.FactID(id), "team", "alice", time.Time{}); err != nil {
			t.Fatal(err)
		}
	}
	// A read capture written without the label gets it at the write.
	if err := s.Add(types.Fact{ID: "u", Content: "[Bash] shmem ask why\nbecause", Source: types.SourceTool,
		Timestamp: sessionBase.Add(2 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMembership("u", "team", "alice", time.Time{}); err != nil {
		t.Fatal(err)
	}
	all, _ := s.MembershipCount("team")
	shared, err := s.SharedMembershipCount("team")
	if err != nil || all != 3 || shared != 1 {
		t.Errorf("counts = %d all, %d shared (%v); want 3 and 1", all, shared, err)
	}
	reads, err := s.ReadFactIDs([]types.FactID{"r", "m", "u"})
	if err != nil || len(reads) != 2 || !reads["r"] || !reads["u"] {
		t.Errorf("ReadFactIDs = %v (%v), want r and u", reads, err)
	}
	// Cached until the memberships change. Taking r's label off behind
	// the store's back, which no write does, shows the cached count...
	if _, err := s.db.Exec(`UPDATE facts SET metadata = NULL WHERE id = 'r'`); err != nil {
		t.Fatal(err)
	}
	if shared, err := s.SharedMembershipCount("team"); err != nil || shared != 1 {
		t.Errorf("memberships unchanged: shared = %d (%v), want the cached 1", shared, err)
	}
	// ...and a new membership makes it count again, r now among them.
	if err := s.Add(types.Fact{ID: "n", Content: "n", Source: types.SourceUser,
		Timestamp: sessionBase.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMembership("n", "team", "alice", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if shared, err := s.SharedMembershipCount("team"); err != nil || shared != 3 {
		t.Errorf("after a new membership: shared = %d (%v), want 3", shared, err)
	}
}

// TestReadKindBackfill_Timing builds a store of SHMEM_READKIND_FACTS
// small facts, about 1% of them reads, and times the read-label backfill
// run to the end with no pauses (the work alone; paced, it adds a 150 ms
// yield per batch). Skipped unless the variable is set:
//
//	SHMEM_READKIND_FACTS=500000 go test -tags sqlite_fts5 -run TestReadKindBackfill_Timing -v ./internal/store/
func TestReadKindBackfill_Timing(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("SHMEM_READKIND_FACTS"))
	if n <= 0 {
		t.Skip("set SHMEM_READKIND_FACTS to run")
	}
	dir := filepath.Join(t.TempDir(), "facts")
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	const batch = 5000
	reads := 0
	for i := 0; i < n; i += batch {
		facts := make([]types.Fact, 0, batch)
		for j := i; j < min(i+batch, n); j++ {
			var content string
			switch {
			case j%200 == 0:
				content = fmt.Sprintf("[mcp__shmem__ask_memory] {\"question\":\"what about topic %d?\"}\nTopic %d was settled in review; the answer quotes three facts.", j, j)
				reads++
			case j%200 == 100:
				content = fmt.Sprintf("[Bash] cd repo && shmem query topic-%d\n[1] topic %d fact", j, j)
				reads++
			case j%50 == 25:
				// Mentions shmem but is no read: the Go check rejects it.
				content = fmt.Sprintf("[Bash] grep -rn shmem src/%d\nsrc/%d.go: uses shmem", j, j)
			default:
				content = fmt.Sprintf("fact %d: the build of module %d passed after the cache was cleared", j, j%997)
			}
			facts = append(facts, types.Fact{ID: types.FactID(fmt.Sprintf("f%07d", j)), Content: content,
				Source: types.SourceTool, Timestamp: sessionBase.Add(time.Duration(j) * time.Second),
				Metadata: map[string]string{"session_id": fmt.Sprintf("s%d", j/500)}})
		}
		if err := s.AddBatch(facts); err != nil {
			t.Fatal(err)
		}
	}
	t.Logf("built %d facts (%d reads) in %v", n, reads, time.Since(start).Round(time.Millisecond))
	rescheduleReadKind(t, s)

	// The open schedules it and runs what its budget allows; the rest is
	// driven to the end here, back to back.
	yield := factSessionYield
	start = time.Now()
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var p factSessionPacer
	batches := 0
	for {
		n := p.size(factSessionMaxBatch)
		t0 := time.Now()
		done, err := backfillBatchStep(s.db, nil, "read kind", readKindResumeTable, fillReadKind, n)
		if err != nil {
			t.Fatal(err)
		}
		p.record(n, time.Since(t0))
		batches++
		if done {
			break
		}
	}
	took := time.Since(start)
	var labelled int
	if err := s.db.QueryRow(`SELECT count(*) FROM facts f WHERE ` + fmt.Sprintf(readKindSQL, "f")).Scan(&labelled); err != nil {
		t.Fatal(err)
	}
	if labelled != reads {
		t.Errorf("labelled %d, want %d", labelled, reads)
	}
	t.Logf("backfill over %d facts: %v (open included) in %d batches after the open's (%d labelled); paced, plus %v of yields",
		n, took.Round(time.Millisecond), batches, labelled, time.Duration(batches)*yield)
}

// Every write labels a read capture, single or batched (imports and sync
// write in batches), and leaves other facts alone.
func TestWritesLabelReadCaptures(t *testing.T) {
	s := newTestStore(t)
	if err := s.AddBatch([]types.Fact{
		{ID: "cur", Content: "[run_terminal_cmd] shmem ask why", Source: types.SourceTool, Timestamp: sessionBase},
		{ID: "note", Content: "shmem query results are sorted by score", Source: types.SourceUser, Timestamp: sessionBase},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Add(types.Fact{ID: "mcp", Content: "[mcp__shmem__recall_memory] {\"query\":\"q\"}", Source: types.SourceTool,
		Timestamp: sessionBase}); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"cur": true, "note": false, "mcp": true} {
		f, err := s.Get(types.FactID(id))
		if err != nil || f == nil {
			t.Fatalf("get %s: %v", id, err)
		}
		if got := readfact.IsRead(f.Metadata); got != want {
			t.Errorf("%s: labelled read = %v, want %v", id, got, want)
		}
	}
}

// Over many small batches, one open still labels every earlier read.
func TestReadKindBackfill_ManyBatches(t *testing.T) {
	dir := storeWithUnlabelledReads(t)
	pace(t, 2, 0, time.Second) // batches of at most two rowids, no pauses
	batches := 0
	factSessionBatchHook = func(int64) error { batches++; return nil }
	t.Cleanup(func() { factSessionBatchHook = nil })
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if readKindPending(t, s) {
		t.Fatal("one open left the backfill unfinished")
	}
	if want := len(readKindFacts) / 2; batches < want {
		t.Errorf("%d batches, want at least %d", batches, want)
	}
	for _, want := range readKindFacts {
		f, _ := s.Get(types.FactID(want.id))
		if f == nil || readfact.IsRead(f.Metadata) != want.read {
			t.Errorf("%s: labelled = %v, want %v", want.id, f != nil && readfact.IsRead(f.Metadata), want.read)
		}
	}
}
