package staging

import (
	"database/sql"
	"errors"
	"path/filepath"
	"slices"
	"strings"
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
// nomination's goes, and a redacted or narrated one loses its reads and
// the text written from them, and waits in review for a scan to write
// it again.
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
	m3 := insertReadTest(t, dbPath, "An older nomination's distilled fact", nil, 20*time.Minute)

	addItems(t, root,
		Item{ID: "n-raw", Title: "raw", SourceIDs: []string{w1, r1, w2}},
		Item{ID: "n-reads", Title: "reads", SourceIDs: []string{r1, r2}},
		Item{ID: "n-w3", Title: "w3", SourceIDs: []string{w3}},
		Item{ID: "n-dup", Title: "dup", SourceIDs: []string{w3, r2}},
		Item{ID: "n-narr", Title: "narr", SourceIDs: []string{w1, r2}, ShipIDs: []string{m1}, Form: FormNarrate},
		Item{ID: "n-red", Title: "red", SourceIDs: []string{w3, r1, w2}, ShipIDs: []string{w3, m2, w2}, Form: FormRedact},
		Item{ID: "n-old", Title: "old", SourceIDs: []string{w2, r2}, DistilledID: m3},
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
	rewrite := slices.Clone(fix.Rewrite)
	slices.Sort(rewrite)
	if !slices.Equal(rewrite, []string{"n-narr", "n-old", "n-red"}) || fix.Warning != "" {
		t.Errorf("fix = %+v", fix)
	}

	after := itemsByID(t, root)
	if it := after["n-raw"]; it.Status != StatusStaged || !slices.Equal(it.SourceIDs, []string{w1, w2}) {
		t.Errorf("n-raw = %+v, want its span without the read, still staged", it)
	}
	if it := after["n-reads"]; it.Status != StatusDiscarded || it.Note != discardedReadsNote {
		t.Errorf("n-reads = %+v, want discarded with a note", it)
	}
	if _, ok := after["n-dup"]; ok {
		t.Errorf("n-dup still in staging")
	}
	for id, want := range map[string]struct {
		span []string
		form string
	}{"n-narr": {[]string{w1}, FormNarrate}, "n-red": {[]string{w3, w2}, FormRedact}, "n-old": {[]string{w2}, FormNarrate}} {
		it := after[id]
		if it.Status != StatusStaged || !slices.Equal(it.SourceIDs, want.span) || it.Form != want.form ||
			!it.NeedsRewrite() || it.Shipping() != nil || it.Note != rewriteNote {
			t.Errorf("%s = %+v, want staged as %v in form %s, shipping nothing until rewritten", id, it, want.span, want.form)
		}
	}
	for _, id := range []string{"n-w3", "n-clean", "n-shared", "n-disc"} {
		b, a := before[id], after[id]
		if a.Status != b.Status || !slices.Equal(a.SourceIDs, b.SourceIDs) || !a.Touched().Equal(b.Touched()) {
			t.Errorf("%s changed: %+v -> %+v", id, b, a)
		}
	}
	// What was written for them from the reads is gone; the span
	// facts are the user's memory and stay, reads included.
	for _, id := range []string{m1, m2, m3} {
		if hasFact(t, dbPath, id) {
			t.Errorf("minted fact %s outlived the reads it was written from", id)
		}
	}
	for _, id := range []string{w1, w2, w3, r1, r2} {
		if !hasFact(t, dbPath, id) {
			t.Errorf("source fact %s was deleted", id)
		}
	}

	if r := Replay(root); r != nil {
		t.Errorf("replay = %+v, want none", r)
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

// A narration the pass took reads out of is written again by the next
// scan, from the rest of its span, and can then be shared; until then
// it cannot.
func TestFixReadNominationsRewrites(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[mcp__shmem__ask_memory] {\"question\":\"why the clamp?\"}\nBecause Burst.", readfact.Label(nil), 49*time.Minute)
	w2 := insertReadTest(t, dbPath, "Clamp now holds under load", nil, 48*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated: asked shmem why, it said Burst", map[string]string{"distilled_from": w1}, 20*time.Minute)
	addItems(t, root, Item{ID: "n-narr", Title: "narr", Rule: "gotchas", SourceIDs: []string{w1, r1, w2}, ShipIDs: []string{m1}, Form: FormNarrate})
	skipArrived(root, dbPath)

	fix, err := FixReadNominations(testPub(root, dbPath))
	if err != nil || !fix.Done || !slices.Equal(fix.Rewrite, []string{"n-narr"}) {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	if _, _, err := ResolveNominationID(root, "n-narr"); !errors.Is(err, ErrNotStaged) {
		t.Fatalf("sharing it before the rewrite: %v, want refused", err)
	}

	res, err := Scan(root, dbPath, scanLLM{nomination: "[]"}, time.Time{}, "", "dan", "test")
	if err != nil || len(res.Warnings) != 0 {
		t.Fatalf("scan: %+v %v", res, err)
	}
	it := itemsByID(t, root)["n-narr"]
	if it.Status != StatusStaged || it.NeedsRewrite() || it.Form != FormNarrate || it.Note != "" ||
		!slices.Equal(it.SourceIDs, []string{w1, w2}) || len(it.ShipIDs) == 0 || slices.Contains(it.ShipIDs, m1) {
		t.Fatalf("after the scan: %+v, want it narrated again from [w1 w2], still in review", it)
	}
	ids, _, err := ResolveNominationID(root, "n-narr")
	if err != nil || !slices.Equal(ids, it.ShipIDs) {
		t.Fatalf("sharing it after the rewrite: %v %v", ids, err)
	}
}

// A redaction the pass took reads out of is redacted again by the next
// scan, leaving out what its hide list names, and the redacted draft is
// read by the share check as a merged one is.
func TestFixReadNominationsRewritesARedaction(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, clientRules)
	ids := seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	r1 := insertReadTest(t, dbPath, "[Bash] shmem ask \"who was the client?\"\nAcme Corp.", nil, 30*time.Minute)
	stand := insertReadTest(t, dbPath, "Closed the pilot with [client], who shmem said was Acme.", map[string]string{"redacted_by": "share-redaction"}, 20*time.Minute)
	addItems(t, root, Item{ID: "n-red", Title: "Pilot closed", Rule: "wins", Project: "proj",
		SourceIDs: []string{string(ids[0]), r1, string(ids[1])}, ShipIDs: []string{stand, string(ids[1])},
		Form: FormRedact, Hide: []string{"the client's name"}})
	skipArrived(root, dbPath)

	if fix, err := FixReadNominations(testPub(root, dbPath)); err != nil || !slices.Equal(fix.Rewrite, []string{"n-red"}) {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	l := newFormLLM("[]", hideAcme)
	if _, err := Scan(root, dbPath, l, time.Time{}, "", "dan", "test"); err != nil {
		t.Fatal(err)
	}
	it := itemsByID(t, root)["n-red"]
	if it.NeedsRewrite() || it.Form != FormRedact || it.Note != "" || len(it.ShipIDs) != 2 || it.ShipIDs[1] != string(ids[1]) {
		t.Fatalf("after the scan: %+v, want it redacted again, the second fact as itself", it)
	}
	if got := getFact(t, dbPath, it.ShipIDs[0]).Content; got != "Closed the pilot with [client] today." {
		t.Errorf("stand-in = %q", got)
	}
	calls := l.called()
	if len(calls) != 2 || calls[0] != "redact" || !strings.HasPrefix(calls[1], "check:") || strings.Contains(calls[1], "Acme") {
		t.Errorf("calls = %q, want one redaction, then the draft checked", calls)
	}
}

// A replay segment's scan leaves a nomination waiting to be rewritten
// alone: only a scan that holds the scan lock rewrites it.
func TestFixReadNominationsNotRewrittenByAReplay(t *testing.T) {
	root, dbPath := scanEnv(t)
	writeRules(t, root, "rules:\n  - title: gotchas\n    criteria: gotcha stuff\n")
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated", map[string]string{"distilled_from": w1}, 20*time.Minute)
	addItems(t, root, Item{ID: "n-narr", Title: "narr", Rule: "gotchas", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate})
	if _, err := FixReadNominations(testPub(root, dbPath)); err != nil {
		t.Fatal(err)
	}
	if _, err := StartReplay(root, dbPath, time.Now().Add(-time.Hour), 1, false); err != nil {
		t.Fatal(err)
	}
	runReplay(t, root, dbPath, scanLLM{nomination: "[]"})
	if it := itemsByID(t, root)["n-narr"]; !it.NeedsRewrite() {
		t.Fatalf("a replay segment rewrote it: %+v", it)
	}
}

// Until the pass has run, a nomination shipping text written from a
// span that holds a read cannot be shared; one without reads can.
func TestRefuseReadNomination(t *testing.T) {
	root, dbPath := scanEnv(t)
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	unlabel(t, dbPath, r1)
	w2 := insertReadTest(t, dbPath, "Clamp holds", nil, 48*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated from the read", map[string]string{"distilled_from": w1}, 20*time.Minute)
	m2 := insertReadTest(t, dbPath, "Narrated", map[string]string{"distilled_from": w2}, 20*time.Minute)
	addItems(t, root,
		Item{ID: "n-reads", Title: "reads", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate},
		Item{ID: "n-clean", Title: "clean", SourceIDs: []string{w2}, ShipIDs: []string{m2}, Form: FormNarrate})
	pub := testPub(root, dbPath)
	if err := RefuseReadNomination(pub, "n-reads"); !errors.Is(err, ErrNotStaged) {
		t.Errorf("n-reads before the pass: %v, want refused", err)
	}
	if err := RefuseReadNomination(pub, "n-clean"); err != nil {
		t.Errorf("n-clean: %v, want allowed", err)
	}
}

// A fact whose kind a caller set is what the caller says, even when its
// content looks like a read capture: the store does not label it, and
// sharing and the scan read the label. The pass and the refusal agree
// with them rather than read the content on their own.
func TestReadNominationsFollowTheStoresLabel(t *testing.T) {
	root, dbPath := scanEnv(t)
	note := insertReadTest(t, dbPath, "[mcp__shmem__ask_memory] {\"question\":\"clamp\"}\nThe clamp holds.",
		map[string]string{"kind": "note"}, 50*time.Minute)
	read := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	note2 := insertReadTest(t, dbPath, "[mcp__shmem__recall_memory] {\"query\":\"clamp\"}\n[1] a fact",
		map[string]string{"kind": "note"}, 48*time.Minute)
	read2 := insertReadTest(t, dbPath, "[Bash] shmem ask why the clamp", nil, 47*time.Minute)
	mNote := insertReadTest(t, dbPath, "Narrated from the note", map[string]string{"distilled_from": note2}, 20*time.Minute)
	mRead := insertReadTest(t, dbPath, "Narrated from the read", map[string]string{"distilled_from": read2}, 20*time.Minute)
	addItems(t, root,
		Item{ID: "n-note", Title: "note", SourceIDs: []string{note}},
		Item{ID: "n-read", Title: "read", SourceIDs: []string{read}},
		Item{ID: "m-note", Title: "note", SourceIDs: []string{note2}, ShipIDs: []string{mNote}, Form: FormNarrate},
		Item{ID: "m-read", Title: "read", SourceIDs: []string{read2}, ShipIDs: []string{mRead}, Form: FormNarrate})
	pub := testPub(root, dbPath)
	if err := RefuseReadNomination(pub, "m-note"); err != nil {
		t.Errorf("m-note: %v, want allowed as sharing allows it", err)
	}
	if err := RefuseReadNomination(pub, "m-read"); !errors.Is(err, ErrNotStaged) {
		t.Errorf("m-read: %v, want refused", err)
	}
	fix, err := FixReadNominations(pub)
	if err != nil || !fix.Done {
		t.Fatalf("fix: %+v %v", fix, err)
	}
	for _, id := range slices.Concat(fix.Trimmed, fix.Discarded, fix.Merged, fix.Rewrite) {
		if strings.HasSuffix(id, "-note") {
			t.Errorf("fix = %+v, changed %s", fix, id)
		}
	}
	if !slices.Contains(fix.Discarded, "n-read") {
		t.Errorf("fix = %+v, want n-read discarded", fix)
	}
}

// While a segment of a replay is being scanned the pass waits: nothing
// changes, and it is not done.
func TestFixReadNominationsWaitsForAReplaySegment(t *testing.T) {
	root, dbPath := scanEnv(t)
	insertReadTest(t, dbPath, "Old work", nil, 72*time.Hour)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem ask why", nil, time.Hour)
	addItems(t, root, Item{ID: "n-reads", Title: "reads", SourceIDs: []string{r1}})
	if _, err := StartReplay(root, dbPath, time.Now().Add(-100*time.Hour), 2, false); err != nil {
		t.Fatal(err)
	}
	release := trySegmentLock(root, 1)
	if release == nil {
		t.Fatal("segment lock")
	}
	fix, err := FixReadNominations(testPub(root, dbPath))
	release()
	if err != nil || fix.Done || fix.Changed() {
		t.Fatalf("fix beside a segment scan: %+v %v", fix, err)
	}
	if it := itemsByID(t, root)["n-reads"]; it.Status != StatusStaged {
		t.Fatalf("changed beside a segment scan: %+v", it)
	}
	if fix, err = FixReadNominations(testPub(root, dbPath)); err != nil || !fix.Done || len(fix.Discarded) != 1 {
		t.Fatalf("fix after it: %+v %v", fix, err)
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

// Nominations imported from another workspace after the pass ran can
// hold reads: the import reopens the pass, sharing refuses one built from
// reads until it runs, and it then takes the reads out of them.
func TestImportPendingReopensTheReadsPass(t *testing.T) {
	root, dbPath := scanEnv(t)
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated from the read", map[string]string{"distilled_from": w1}, 20*time.Minute)
	pub := testPub(root, dbPath)
	if fix, err := FixReadNominations(pub); err != nil || !fix.Done {
		t.Fatalf("first pass: %+v %v", fix, err)
	}
	n, err := ImportPending(root, []Item{{ID: "n-moved", Title: "moved", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate}})
	if err != nil || n != 1 {
		t.Fatalf("import: %d %v", n, err)
	}
	if err := RefuseReadNomination(pub, "n-moved"); !errors.Is(err, ErrNotStaged) {
		t.Errorf("sharing the imported nomination before the pass: %v, want refused", err)
	}
	fix, err := FixReadNominations(pub)
	if err != nil || !fix.Done || !slices.Equal(fix.Rewrite, []string{"n-moved"}) {
		t.Fatalf("pass after the import: %+v %v", fix, err)
	}
	if it := itemsByID(t, root)["n-moved"]; !it.NeedsRewrite() || !slices.Equal(it.SourceIDs, []string{w1}) {
		t.Errorf("n-moved = %+v, want it waiting for a rewrite without the read", it)
	}
}

// A nomination shared before reads were left out, and returned to review
// after the pass ran, is held like one the pass never saw: sharing
// refuses it, and the reopened pass takes the reads out of it.
func TestRestageReopensTheReadsPass(t *testing.T) {
	root, dbPath := scanEnv(t)
	w1 := insertReadTest(t, dbPath, "Fixed the burst clamp", nil, 50*time.Minute)
	r1 := insertReadTest(t, dbPath, "[Bash] shmem query clamp", nil, 49*time.Minute)
	m1 := insertReadTest(t, dbPath, "Narrated from the read", map[string]string{"distilled_from": w1}, 20*time.Minute)
	addItems(t, root, Item{ID: "n-shared", Title: "shared", SourceIDs: []string{w1, r1}, ShipIDs: []string{m1}, Form: FormNarrate, Status: StatusShared})
	pub := testPub(root, dbPath)
	if fix, err := FixReadNominations(pub); err != nil || !fix.Done || fix.Changed() {
		t.Fatalf("first pass: %+v %v", fix, err)
	}
	if err := Restage(root, "n-shared"); err != nil {
		t.Fatal(err)
	}
	if err := RefuseReadNomination(pub, "n-shared"); !errors.Is(err, ErrNotStaged) {
		t.Errorf("sharing it again: %v, want refused", err)
	}
	fix, err := FixReadNominations(pub)
	if err != nil || !fix.Done || !slices.Equal(fix.Rewrite, []string{"n-shared"}) {
		t.Fatalf("pass after the restage: %+v %v", fix, err)
	}
	if it := itemsByID(t, root)["n-shared"]; !it.NeedsRewrite() || !slices.Equal(it.SourceIDs, []string{w1}) {
		t.Errorf("n-shared = %+v, want it waiting for a rewrite without the read", it)
	}
}
