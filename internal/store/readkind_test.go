package store

import (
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

// readKindFacts are captures from before reads were labelled: which are
// reads, and the metadata each was written with.
var readKindFacts = []struct {
	id, content string
	meta        map[string]string
	read        bool // labelled by the backfill
}{
	{"mcp-ask", "[mcp__shmem__ask_memory] {\"question\":\"what did we decide?\"}\nWe decided to ship.", map[string]string{"session_id": "S"}, true},
	{"mcp-recall", "[mcp__abc123__recall_memory] {\"query\":\"deploy\"}\n[1] a fact", nil, true},
	{"gateway", "[shmem_ask_memory] {\"question\":\"q\"}\nanswer", map[string]string{}, true},
	{"bash-query", "[Bash] cd sub && shmem query deploy\n[1] a fact about deploys", map[string]string{"session_id": "S"}, true},
	{"bash-exe", "[Bash] C:\\tools\\SHMEM.EXE ask \"why\"\nbecause", nil, true},
	// Stored prose that starts with the command is a note about shmem:
	// the hook skipped typed commands before reads were labelled.
	{"prose", "shmem ask what is the plan", nil, false},
	// A user's own kind is theirs: the label goes beside it.
	{"user-kind", "[mcp__shmem__ask_memory] {\"question\":\"q\"}\na", map[string]string{"kind": "note"}, true},
	// Not reads.
	{"bash-grep", "[Bash] grep -rn shmem src\nsrc/a.go: shmem ask", nil, false},
	{"mention", "we should make shmem ask faster", nil, false},
	{"other-tool", "[mcp__shmem__add_memory] {\"content\":\"x\"}", nil, false},
	{"plain", "the deploy runs on Fridays", map[string]string{"session_id": "S"}, false},
}

// rescheduleReadKind closes s and makes the next open of dir run the
// read-label backfill again, as on a store from before it existed.
func rescheduleReadKind(t *testing.T, s *FactStore) {
	t.Helper()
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

// The open after an upgrade labels earlier reads, MCP and shell alike, and
// leaves every other fact as it was. The rest of a read's metadata,
// a user's kind included, survives, it stays findable by keyword, and the
// backfill is recorded as done.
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
			if f.Metadata[k] != v {
				t.Errorf("%s: metadata %s = %q, want %q kept", want.id, k, f.Metadata[k], v)
			}
		}
		if f.Content != want.content {
			t.Errorf("%s: content changed", want.id)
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

// One open does at most its budget and the next resumes from the last
// committed batch, labelling each read once.
func TestReadKindBackfill_Resumes(t *testing.T) {
	pace(t, 2, 0, 0) // one batch of two rowids per open
	dir := storeWithUnlabelledReads(t)
	opens := 0
	for ; opens < 2*len(readKindFacts); opens++ {
		s, err := Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		pending := readKindPending(t, s)
		s.Close()
		if !pending {
			break
		}
	}
	if want := (len(readKindFacts) + 1) / 2; opens+1 < want {
		t.Errorf("finished after %d opens, want about %d (one batch each)", opens+1, want)
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ids := make([]types.FactID, len(readKindFacts))
	for i, f := range readKindFacts {
		ids[i] = types.FactID(f.id)
	}
	reads, err := s.ReadFactIDs(ids)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range readKindFacts {
		if reads[types.FactID(f.id)] != f.read {
			t.Errorf("%s: read = %v, want %v", f.id, reads[types.FactID(f.id)], f.read)
		}
	}
}

// The idle drain (metaBackfillStep, run by the ranking build and
// FinishSessionBackfill) finishes the read-label backfill too.
func TestReadKindBackfill_FinishedByDrain(t *testing.T) {
	pace(t, 1, 0, 0)
	dir := storeWithUnlabelledReads(t)
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if !readKindPending(t, s) {
		t.Fatal("want the backfill unfinished after one one-rowid batch")
	}
	done, err := s.FinishSessionBackfill(t.Context(), time.Second, nil)
	if err != nil || !done {
		t.Fatalf("FinishSessionBackfill = %v, %v", done, err)
	}
	if readKindPending(t, s) {
		t.Error("read-label backfill still pending after the drain")
	}
	f, _ := s.Get("bash-query")
	if f == nil || !readfact.IsRead(f.Metadata) {
		t.Errorf("bash-query not labelled by the drain: %v", f)
	}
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
	// A read stored before capture labelled them: known by its content.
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
	// Cached until the memberships change: a new one is counted.
	if err := s.Add(types.Fact{ID: "n", Content: "n", Source: types.SourceUser,
		Timestamp: sessionBase.Add(3 * time.Minute)}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddMembership("n", "team", "alice", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if shared, err := s.SharedMembershipCount("team"); err != nil || shared != 2 {
		t.Errorf("after a new membership: shared = %d (%v), want 2", shared, err)
	}
	reads, err := s.ReadFactIDs([]types.FactID{"r", "m", "u"})
	if err != nil || len(reads) != 2 || !reads["r"] || !reads["u"] {
		t.Errorf("ReadFactIDs = %v (%v), want r and u", reads, err)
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
