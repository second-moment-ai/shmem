package staging

import (
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/shares"
)

// A changed target is stored apart from the nomination's own, is where
// every share path with no target sends it, and clears when aimed back.
func TestRetargetStoresAndClearsTheChoice(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-1", Title: "a moment", SourceIDs: []string{"a", "b"}, Target: "eng"})
	ib.Add(Item{ID: "n-2", Title: "unaimed", SourceIDs: []string{"c"}})
	ib.Close()

	res, err := Retarget(root, "n-1", "notes", "team", nil, "alice", "")
	if err != nil || res.From != "eng" || res.To != "notes" || res.Override != "notes" {
		t.Fatalf("Retarget = %+v, %v; want eng → notes", res, err)
	}
	ib, _ = Open(root)
	it, _ := ib.Get("n-1")
	ib.Close()
	if it.Target != "eng" || it.TargetOverride != "notes" || it.Aim() != "notes" {
		t.Fatalf("item target %q override %q aim %q; want eng, notes, notes", it.Target, it.TargetOverride, it.Aim())
	}
	if _, to, err := ResolveNominationID(root, "n-1"); err != nil || to != "notes" {
		t.Errorf("ResolveNominationID target = %q, %v; want notes", to, err)
	}

	// Aiming it back at its own target clears the choice.
	if res, err = Retarget(root, "n-1", "eng", "team", nil, "alice", ""); err != nil || res.Override != "" || res.To != "eng" {
		t.Fatalf("back to eng = %+v, %v", res, err)
	}
	if _, to, _ := ResolveNominationID(root, "n-1"); to != "eng" {
		t.Errorf("after clearing, target = %q; want eng", to)
	}
	// An unaimed nomination aimed at the default target stores nothing.
	if res, err = Retarget(root, "n-2", "team", "team", nil, "alice", ""); err != nil || !res.Unchanged || res.Override != "" {
		t.Errorf("unaimed → default = %+v, %v; want unchanged", res, err)
	}
	// And from elsewhere back with an empty target.
	Retarget(root, "n-2", "notes", "team", nil, "alice", "")
	if res, err = Retarget(root, "n-2", "", "team", nil, "alice", ""); err != nil || res.From != "notes" || res.To != "team" || res.Override != "" {
		t.Errorf("clear n-2 = %+v, %v; want notes → team, cleared", res, err)
	}

	// Each change is in the private ledger; an unchanged one is not.
	ledger, err := shares.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	entries, _ := ledger.List(shares.Filter{Action: shares.ActionNominationRetarget})
	if len(entries) != 4 {
		t.Fatalf("ledger has %d retarget entries; want 4", len(entries))
	}
	got := map[string]bool{}
	for _, e := range entries {
		got[e.Selector+":"+e.Refs["from"]+">"+e.Refs["to"]] = true
	}
	for _, want := range []string{"n-1:eng>notes", "n-1:notes>eng", "n-2:team>notes", "n-2:notes>team"} {
		if !got[want] {
			t.Errorf("ledger lacks %s; has %v", want, got)
		}
	}
}

// Two nominations of the same facts for one target are refused, naming
// the one already there; a decided nomination can't be retargeted.
func TestRetargetRefusesADuplicateAndADecidedNomination(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-eng", Title: "for eng", SourceIDs: []string{"a", "b"}, Target: "eng"})
	ib.Add(Item{ID: "n-def", Title: "for the default", SourceIDs: []string{"b", "a"}})
	ib.Add(Item{ID: "n-done", Title: "shared", SourceIDs: []string{"z"}})
	ib.SetStatus("n-done", StatusShared, "")
	ib.Close()

	if _, err := Retarget(root, "n-eng", "team", "team", nil, "alice", ""); err == nil || !strings.Contains(err.Error(), "already nominated for team as n-def") {
		t.Errorf("eng → team = %v; want refused naming n-def", err)
	}
	if _, err := Retarget(root, "n-def", "eng", "team", nil, "alice", ""); err == nil || !strings.Contains(err.Error(), "n-eng") {
		t.Errorf("default → eng = %v; want refused naming n-eng", err)
	}
	// Elsewhere is fine, and then the other may not follow it there.
	if _, err := Retarget(root, "n-eng", "notes", "team", nil, "alice", ""); err != nil {
		t.Fatal(err)
	}
	if _, err := Retarget(root, "n-def", "notes", "team", nil, "alice", ""); err == nil || !strings.Contains(err.Error(), "n-eng") {
		t.Errorf("default → notes = %v; want refused naming n-eng, now aimed there", err)
	}
	if _, err := Retarget(root, "n-done", "notes", "team", nil, "alice", ""); err == nil || !strings.Contains(err.Error(), "shared") {
		t.Errorf("retarget a shared nomination = %v; want refused", err)
	}
}

// A target stored with the user's own account as owner is the same
// project as its bare name: aiming back at it clears the choice, and a
// duplicate spelled the other way is still refused.
func TestRetargetComparesOwnTargetsInOneSpelling(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-1", Title: "a moment", SourceIDs: []string{"a"}, Target: "alice/notes"})
	ib.Add(Item{ID: "n-2", Title: "same facts", SourceIDs: []string{"b"}, Target: "eng"})
	ib.Add(Item{ID: "n-3", Title: "same facts", SourceIDs: []string{"b"}, Target: "alice/notes"})
	ib.Close()
	own := func(t string) string { return strings.TrimPrefix(t, "alice/") }

	if res, err := Retarget(root, "n-1", "notes", "team", own, "alice", ""); err != nil || !res.Unchanged || res.Override != "" {
		t.Errorf("alice/notes → notes = %+v, %v; want unchanged", res, err)
	}
	if _, err := Retarget(root, "n-2", "notes", "team", own, "alice", ""); err == nil || !strings.Contains(err.Error(), "n-3") {
		t.Errorf("eng → notes = %v; want refused naming n-3", err)
	}
}

// A move waits for a writer already holding the store (a scan, say)
// and then sees what it wrote: a nomination of the same facts for the
// new target that landed meanwhile refuses the move, instead of the two
// ending up aimed at one target.
func TestRetargetWaitsForAConcurrentWriter(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-1", Title: "a moment", SourceIDs: []string{"a"}, Target: "eng"})
	ib.Close()

	scan, err := sql.Open("sqlite", filepath.Join(root, "db", "facts", "shmem.db")+"?_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer scan.Close()
	tx, err := scan.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(`INSERT INTO staging_items (id, created, span_hash, source_ids, target) VALUES ('n-2', '2026-01-01T00:00:00Z', ?, '["a"]', 'notes')`, spanHash([]string{"a"})); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() {
		_, err := Retarget(root, "n-1", "notes", "team", nil, "alice", "")
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("the move finished while a writer held the store: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err == nil || !strings.Contains(err.Error(), "already nominated for notes as n-2") {
		t.Fatalf("move after the writer's commit = %v; want refused naming n-2", err)
	}
}

// A share to the chosen target settles the nomination; one to its own
// target no longer does. And a scan's dedup still keys on the own
// target, so the same span isn't nominated again for it.
func TestRetargetedNominationSettlesAndDedups(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	ib.Add(Item{ID: "n-1", Title: "a moment", SourceIDs: []string{"a", "b"}, Target: "eng"})
	ib.Close()
	if _, err := Retarget(root, "n-1", "notes", "team", nil, "alice", ""); err != nil {
		t.Fatal(err)
	}

	ib, _ = Open(root)
	if added, err := ib.Add(Item{Title: "again", SourceIDs: []string{"b", "a"}, Target: "eng"}); err != nil || added {
		t.Errorf("re-nominating the span for eng: added=%v, %v; want deduped", added, err)
	}
	if ok, _ := ib.shareSpan([]string{"a", "b"}, "eng", "team", "", "a"); ok {
		t.Error("a share to eng settled a nomination aimed at notes")
	}
	if ok, _ := ib.shareSpan([]string{"a", "b"}, "notes", "team", "", "a"); !ok {
		t.Error("a share to notes didn't settle the nomination aimed there")
	}
	ib.Close()

	// ResolveNomination by a span member honours the chosen target too.
	ib, _ = Open(root)
	ib.Add(Item{ID: "n-2", Title: "other", SourceIDs: []string{"c"}})
	ib.Close()
	Retarget(root, "n-2", "notes", "team", nil, "alice", "")
	ResolveNomination(root, "c", Placement{FactIDs: []string{"c"}}, "team")
	ib, _ = Open(root)
	if it, _ := ib.Get("n-2"); it.Status != StatusStaged {
		t.Errorf("n-2 = %s after a share to team; aimed at notes, it stays staged", it.Status)
	}
	ib.Close()
	ResolveNomination(root, "c", Placement{FactIDs: []string{"c"}}, "notes")
	ib, _ = Open(root)
	defer ib.Close()
	if it, _ := ib.Get("n-2"); it.Status != StatusShared {
		t.Errorf("n-2 = %s after a share to notes; want shared", it.Status)
	}
}

// A v3 store gains target_override and is stamped v4.
func TestStagingTargetOverrideMigrates(t *testing.T) {
	root := t.TempDir()
	conn, err := sql.Open("sqlite", Path(root))
	if err != nil {
		t.Fatal(err)
	}
	var lines []string
	for _, line := range strings.Split(legacySchema, "\n") {
		if strings.Contains(line, "target_override") {
			continue
		}
		if strings.Contains(line, "narrated_why") {
			line = "\tnarrated_why TEXT NOT NULL DEFAULT ''"
		}
		lines = append(lines, line)
	}
	if _, err := conn.Exec(strings.Join(lines, "\n") + "PRAGMA user_version = 3;"); err != nil {
		t.Fatal(err)
	}
	conn.Exec(`INSERT INTO items (id, created, span_hash, source_ids, target) VALUES ('n-old', '2026-01-01T00:00:00Z', 'h', '["a"]', 'eng')`)
	conn.Close()

	d, err := Open(root)
	if err != nil {
		t.Fatalf("open a v3 store: %v", err)
	}
	it, err := d.Get("n-old")
	d.Close()
	if err != nil || it.Target != "eng" || it.TargetOverride != "" {
		t.Fatalf("old item = %+v, %v", it, err)
	}
	if _, err := Retarget(root, "n-old", "notes", "", nil, "alice", ""); err != nil {
		t.Fatalf("retarget on a migrated store: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "legacy", "staging.db")); err != nil {
		t.Errorf("the imported staging.db should be kept in legacy/: %v", err)
	}
}

// A nomination noted as unaimed stops saying so once the user picks a
// target, and says so again when the choice is undone.
func TestRetargetHidesTheUnaimedNote(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	const note = unaimedNotePrefix + `rule "gotchas" names none`
	ib.Add(Item{ID: "n-1", Title: "unaimed", SourceIDs: []string{"a"}, Note: note})
	ib.Add(Item{ID: "n-2", Title: "blocked", SourceIDs: []string{"b"}, Note: "auto-share blocked: x"})
	ib.Close()
	noteOf := func(id string) string {
		ib, _ := Open(root)
		defer ib.Close()
		it, _ := ib.Get(id)
		return it.Note
	}
	Retarget(root, "n-1", "notes", "team", nil, "alice", "")
	Retarget(root, "n-2", "notes", "team", nil, "alice", "")
	if got := noteOf("n-1"); got != "" {
		t.Errorf("retargeted note = %q; want none", got)
	}
	if got := noteOf("n-2"); got != "auto-share blocked: x" {
		t.Errorf("other note = %q; want kept", got)
	}
	Retarget(root, "n-1", "", "team", nil, "alice", "")
	if got := noteOf("n-1"); got != note {
		t.Errorf("after undo note = %q; want %q", got, note)
	}
}
