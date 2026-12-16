package staging

import (
	"database/sql"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/types"
)

// insertReadTest stores a fact with the given content, metadata and age,
// returning its id.
func insertReadTest(t *testing.T, dbPath, content string, meta map[string]string, ago time.Duration) string {
	t.Helper()
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer memDB.Close()
	id, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: content, Source: types.SourceUser,
		Timestamp: time.Now().Add(-ago), Metadata: meta, CallerUser: "dan",
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	return string(id)
}

// unlabel takes the read label off the fact with this id, as a read
// written before reads were labelled, and the backfill missed, would be.
func unlabel(t *testing.T, dbPath, id string) {
	t.Helper()
	conn, err := sql.Open("sqlite", filepath.Join(dbPath, "facts", "shmem.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	res, err := conn.Exec(`UPDATE facts SET metadata = NULL WHERE id = ?`, id)
	if err != nil {
		t.Fatal(err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		t.Fatalf("unlabel %s: %d rows", id, n)
	}
}

func addItems(t *testing.T, root string, items ...Item) {
	t.Helper()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Close()
	for _, it := range items {
		if ok, err := ib.Add(it); err != nil || !ok {
			t.Fatalf("add %s: %v %v", it.ID, ok, err)
		}
	}
}

func itemsByID(t *testing.T, root string) map[string]Item {
	t.Helper()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ib.Close()
	items, err := ib.List("")
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]Item{}
	for _, it := range items {
		out[it.ID] = it
	}
	return out
}

// Nominations staged before reads were left out of them lose their
// reads once: a span shipped as is keeps the rest, a span of reads
// alone is discarded, a span that without its reads is another
// nomination's goes, and a redacted or narrated one is withdrawn with
// what was minted for it and its moment queued to be nominated again.
// A read is a read by its label or, not yet labelled, by its content.
// Nominations without reads, and shared or discarded ones, stay as
// they were.
func TestFixReadNominations(t *testing.T) {
	root, dbPath := scanEnv(t)
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r2 := insertReadTest(t, dbPath, "[Bash] shmem ask \"why the clamp?\"\nBecause Burst.", nil, 49*time.Minute)
	unlabel(t, dbPath, r2) // known by its content alone
	w2 := insertReadTest(t, dbPath, "Clamp now holds under load", nil, 48*time.Minute)
	r1 := insertReadTest(t, dbPath, "[mcp__shmem__recall_memory] {\"query\":\"clamp\"}", readfact.Label(nil), 47*time.Minute)
	w3 := insertReadTest(t, dbPath, "Wrote up the clamp", nil, 30*time.Minute)
	m1 := insertReadTest(t, dbPath, "A narrated line quoting the read", map[string]string{"distilled_from": w1}, 20*time.Minute)
	m2 := insertReadTest(t, dbPath, "A stand-in", map[string]string{"redacted_by": "share-redaction"}, 20*time.Minute)

	addItems(t, root,
		Item{ID: "n-raw", Title: "raw", SourceIDs: []string{w1, r1, w2}},
		Item{ID: "n-reads", Title: "reads", SourceIDs: []string{r1, r2}},
		Item{ID: "n-w3", Title: "w3", SourceIDs: []string{w3}},
		Item{ID: "n-dup", Title: "dup", SourceIDs: []string{w3, r2}},
		Item{ID: "n-narr", Title: "narr", SourceIDs: []string{w1, r2, w2}, ShipIDs: []string{m1}, Form: FormNarrate},
		Item{ID: "n-red", Title: "red", SourceIDs: []string{w3, r1}, ShipIDs: []string{w3, m2}, Form: FormRedact},
		Item{ID: "n-clean", Title: "clean", SourceIDs: []string{w1, "missing-fact"}},
		Item{ID: "n-shared", Title: "shared", SourceIDs: []string{w1, r1}, Status: StatusShared},
		Item{ID: "n-disc", Title: "disc", SourceIDs: []string{w2, r1}, Status: StatusDiscarded},
	)
	before := itemsByID(t, root)

	fix, err := FixReadNominations(testPub(root, dbPath))
	if err != nil || !fix.Done {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	if !slices.Equal(fix.Trimmed, []string{"n-raw"}) || !slices.Equal(fix.Discarded, []string{"n-reads"}) ||
		!slices.Equal(fix.Merged, []string{"n-dup"}) {
		t.Errorf("fix = %+v", fix)
	}
	withdrawn := slices.Clone(fix.Withdrawn)
	slices.Sort(withdrawn)
	if !slices.Equal(withdrawn, []string{"n-narr", "n-red"}) || fix.Renominate != 2 || fix.Warning != "" {
		t.Errorf("fix = %+v", fix)
	}

	after := itemsByID(t, root)
	if it := after["n-raw"]; it.Status != StatusStaged || !slices.Equal(it.SourceIDs, []string{w1, w2}) {
		t.Errorf("n-raw = %+v, want its span without the read, still staged", it)
	}
	if it := after["n-reads"]; it.Status != StatusDiscarded || it.Note != discardedReadsNote {
		t.Errorf("n-reads = %+v, want discarded with a note", it)
	}
	for _, id := range []string{"n-dup", "n-narr", "n-red"} {
		if _, ok := after[id]; ok {
			t.Errorf("%s still in staging", id)
		}
	}
	for _, id := range []string{"n-w3", "n-clean", "n-shared", "n-disc"} {
		b, a := before[id], after[id]
		if a.Status != b.Status || !slices.Equal(a.SourceIDs, b.SourceIDs) || !a.Touched().Equal(b.Touched()) {
			t.Errorf("%s changed: %+v -> %+v", id, b, a)
		}
	}
	// What was minted for the withdrawn nominations is gone; the span
	// facts are the user's memory and stay, reads included.
	for _, id := range []string{m1, m2} {
		if hasFact(t, dbPath, id) {
			t.Errorf("minted fact %s outlived its nomination", id)
		}
	}
	for _, id := range []string{w1, w2, w3, r1, r2} {
		if !hasFact(t, dbPath, id) {
			t.Errorf("source fact %s was deleted", id)
		}
	}

	// The withdrawn moments are queued for a replay, one segment each,
	// covering their facts but the reads.
	r := Replay(root)
	if r == nil || len(r.Segments) != 2 || r.AutoShare {
		t.Fatalf("replay = %+v, want two nominate-only segments", r)
	}
	if s := r.Segments[0]; s.Total != 3 { // w1, r2, w2: the window drops the read
		t.Errorf("first segment = %+v, want the narrated moment's 3 facts", s)
	}
	if s := r.Segments[1]; s.Total != 1 {
		t.Errorf("second segment = %+v, want the redacted moment's 1 fact", s)
	}

	// Once only: a read nominated now (by an older binary, say) is left
	// to the share refusal.
	addItems(t, root, Item{ID: "n-late", Title: "late", SourceIDs: []string{w1, w3, r1}})
	again, err := FixReadNominations(testPub(root, dbPath))
	if err != nil || !again.Done || again.Changed() {
		t.Fatalf("second run: %+v %v", again, err)
	}
	if it := itemsByID(t, root)["n-late"]; it.Status != StatusStaged || len(it.SourceIDs) != 3 {
		t.Errorf("the pass ran twice: n-late = %+v", it)
	}
}

// A withdrawn narration is nominated again by the replay it queued,
// without the read.
func TestFixReadNominationsRenominates(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[mcp__shmem__ask_memory] {\"question\":\"why the clamp?\"}\nBecause Burst.", readfact.Label(nil), 49*time.Minute)
	w2 := insertReadTest(t, dbPath, "Clamp now holds under load", nil, 48*time.Minute)
	insertReadTest(t, dbPath, "Later work, outside the moment", nil, 10*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated: asked shmem why, it said Burst", map[string]string{"distilled_from": w1}, 20*time.Minute)
	addItems(t, root, Item{ID: "n-narr", Title: "narr", Rule: "gotchas", SourceIDs: []string{w1, r1, w2}, ShipIDs: []string{m1}, Form: FormNarrate})

	fix, err := FixReadNominations(testPub(root, dbPath))
	if err != nil || !fix.Done || len(fix.Withdrawn) != 1 || fix.Renominate != 1 {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	l := scanLLM{nomination: `[{"title": "The clamp", "summary": "s", "rule": "gotchas", "fact_indices": [0, 1], "distill": false}]`}
	if n := runReplay(t, root, dbPath, l); n != 2 {
		t.Fatalf("the replay evaluated %d facts; want the moment's 2, without the read", n)
	}
	var got []Item
	for _, it := range itemsByID(t, root) {
		got = append(got, it)
	}
	if len(got) != 1 || got[0].Status != StatusStaged || !slices.Equal(got[0].SourceIDs, []string{w1, w2}) {
		t.Fatalf("staging after the replay = %+v, want the moment nominated again as [w1 w2]", got)
	}
}

// A replay already under way keeps its range and progress; the moments
// to nominate again join it as segments of their own.
func TestFixReadNominationsJoinsARunningReplay(t *testing.T) {
	root, dbPath := scanEnv(t)
	insertReadTest(t, dbPath, "Old work", nil, 72*time.Hour)
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated", map[string]string{"distilled_from": w1}, 20*time.Minute)
	// A replay the user asked to share: what joins it is still nominated
	// only (NominateOnly).
	running, err := StartReplay(root, dbPath, time.Now().Add(-100*time.Hour), 1, true)
	if err != nil {
		t.Fatal(err)
	}
	// Its one segment has read past the moment: the moment needs a
	// segment of its own.
	running.Segments[0].Cursor = time.Now().Add(-time.Minute)
	if err := saveReplay(root, running); err != nil {
		t.Fatal(err)
	}
	addItems(t, root, Item{ID: "n-narr", Title: "narr", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate})

	fix, err := FixReadNominations(testPub(root, dbPath))
	if err != nil || fix.Renominate != 1 {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	r := Replay(root)
	if r == nil || !sameReplay(*r, running) || len(r.Segments) != 2 || !r.Segments[0].Cursor.Equal(running.Segments[0].Cursor) {
		t.Fatalf("replay = %+v, want the running one with the moment's segment added", r)
	}
	if !r.AutoShare || r.Segments[0].NominateOnly || !r.Segments[1].NominateOnly {
		t.Errorf("replay = %+v, want it still sharing, with only the added segment nominate-only", r)
	}
}

// A segment of a sharing replay that spans the moment does not cover it:
// it would share what the pass withdrew from review, so the moment gets
// a nominate-only segment of its own. A nominate-only replay's segment
// covers it.
func TestFixReadNominationsCoveredOnlyByReview(t *testing.T) {
	for _, share := range []bool{true, false} {
		root, dbPath := scanEnv(t)
		insertReadTest(t, dbPath, "Old work", nil, 72*time.Hour)
		w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
		r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
		m1 := insertReadTest(t, dbPath, "Narrated", map[string]string{"distilled_from": w1}, 20*time.Minute)
		running, err := StartReplay(root, dbPath, time.Now().Add(-100*time.Hour), 1, share)
		if err != nil || len(running.Segments) != 1 {
			t.Fatalf("replay = %+v, %v", running, err)
		}
		addItems(t, root, Item{ID: "n-narr", Title: "narr", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate})

		want := 1 // segments
		if share {
			want = 2
		}
		if fix, err := FixReadNominations(testPub(root, dbPath)); err != nil || len(fix.Withdrawn) != 1 || fix.Renominate != want-1 {
			t.Fatalf("share=%v: fix: %+v %v", share, fix, err)
		}
		r := Replay(root)
		if r == nil || len(r.Segments) != want || (share && !r.Segments[1].NominateOnly) {
			t.Errorf("share=%v: replay = %+v, want %d segments, an added one nominate-only", share, r, want)
		}
	}
}

// Until the store has labelled its earlier reads the pass waits: nothing
// changes, and it is not done.
func TestFixReadNominationsWaitsForLabels(t *testing.T) {
	root, dbPath := scanEnv(t)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem ask why", nil, time.Hour)
	addItems(t, root, Item{ID: "n-reads", Title: "reads", SourceIDs: []string{r1}})
	labelsPending = func(string) (bool, error) { return true, nil }
	fix, err := FixReadNominations(testPub(root, dbPath))
	labelsPending = readLabelsPending
	if err != nil || fix.Done || fix.Changed() {
		t.Fatalf("fix with labels pending: %+v %v", fix, err)
	}
	if it := itemsByID(t, root)["n-reads"]; it.Status != StatusStaged {
		t.Fatalf("changed with labels pending: %+v", it)
	}
	if fix, err = FixReadNominations(testPub(root, dbPath)); err != nil || !fix.Done || len(fix.Discarded) != 1 {
		t.Fatalf("fix once labelled: %+v %v", fix, err)
	}
}

// While a scan runs the pass waits: nothing changes, and it is not done.
func TestFixReadNominationsWaitsForAScan(t *testing.T) {
	root, dbPath := scanEnv(t)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem ask why", nil, time.Hour)
	addItems(t, root, Item{ID: "n-reads", Title: "reads", SourceIDs: []string{r1}})
	release := tryScanLock(root)
	fix, err := FixReadNominations(testPub(root, dbPath))
	release()
	if err != nil || fix.Done || fix.Changed() {
		t.Fatalf("fix under a scan: %+v %v", fix, err)
	}
	if it := itemsByID(t, root)["n-reads"]; it.Status != StatusStaged {
		t.Fatalf("changed under a scan: %+v", it)
	}
	if fix, err = FixReadNominations(testPub(root, dbPath)); err != nil || !fix.Done || len(fix.Discarded) != 1 {
		t.Fatalf("fix after the scan: %+v %v", fix, err)
	}
}
