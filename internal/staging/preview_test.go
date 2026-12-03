package staging

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// PreviewNomination resolves what sharing a nomination would publish: the
// verbatim span for a span nomination, and the single distilled fact for
// a distilled one — so a reviewer sees exactly the content that ships.
func TestPreviewNomination(t *testing.T) {
	root := t.TempDir()
	t.Setenv("SHMEM_ROOT", root)
	t.Setenv("HOME", root) // keep remotes.Load away from the real ~/.shmem
	dbPath := filepath.Join(t.TempDir(), "db")

	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(content string, meta map[string]string) types.FactID {
		id, err := memDB.InsertFact(types.Fact{
			ID: types.NewFactID(), Content: content, Source: types.SourceUser,
			Timestamp: time.Now(), CallerUser: "dan", Metadata: meta,
		})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	f1 := mk("first source fact", nil)
	f2 := mk("second source fact", nil)
	f3 := mk("third source fact", nil)
	distilled := mk("# Distilled\n\nA clean summary of the span.",
		map[string]string{"distilled_from": string(f1) + "," + string(f2) + "," + string(f3)})
	memDB.Save()
	memDB.Close()

	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	// Different source sets → distinct span hashes, so both items persist.
	if _, err := ib.Add(Item{ID: "n-span", Title: "span nom", Rule: "shmem-and-memory",
		Target: "shmem-team", SourceIDs: []string{string(f1), string(f2)}}); err != nil {
		t.Fatal(err)
	}
	if _, err := ib.Add(Item{ID: "n-dist", Title: "distilled nom", Rule: "shmem-and-memory",
		Target: "shmem-team", SourceIDs: []string{string(f1), string(f2), string(f3)},
		DistilledID: string(distilled)}); err != nil {
		t.Fatal(err)
	}
	ib.Close()

	// Span nomination: ships the verbatim source facts.
	p, err := PreviewNomination(root, dbPath, "n-span", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if p.Distilled {
		t.Error("span nomination must not report Distilled")
	}
	if p.SourceCount != 2 || len(p.Facts) != 2 {
		t.Fatalf("span: SourceCount=%d Facts=%d, want 2/2", p.SourceCount, len(p.Facts))
	}
	if p.Facts[0].Content != "first source fact" || p.Facts[1].Content != "second source fact" {
		t.Errorf("span facts out of order or wrong: %q, %q", p.Facts[0].Content, p.Facts[1].Content)
	}
	if p.Target != "shmem-team" {
		t.Errorf("target = %q, want shmem-team", p.Target)
	}

	// Distilled nomination: ships the single distilled fact; SourceCount
	// still reflects the span it was distilled from.
	p, err = PreviewNomination(root, dbPath, "n-dist", "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Distilled {
		t.Error("distilled nomination must report Distilled")
	}
	if p.SourceCount != 3 {
		t.Errorf("SourceCount = %d, want 3 (the span behind the distillation)", p.SourceCount)
	}
	if len(p.Facts) != 1 || !strings.Contains(p.Facts[0].Content, "clean summary") {
		t.Fatalf("distilled preview should be the one distilled fact: %+v", p.Facts)
	}

	// A missing nomination errors rather than returning an empty preview.
	if _, err := PreviewNomination(root, dbPath, "n-nope", "dan", "test"); err == nil {
		t.Error("missing nomination must error")
	}
}

func TestKindOf(t *testing.T) {
	for _, tc := range []struct {
		sources            int
		narrated, redacted bool
		ships              int
		want               string
	}{
		{3, false, false, 3, "span of 3 fact(s)"},
		{3, false, false, 0, "span of 3 fact(s)"}, // count unknown (an older server)
		{6, false, false, 4, "span of 6 fact(s), 4 ship"},
		{3, false, true, 3, "redacted span of 3 fact(s)"},
		{3, false, true, 9, "redacted span of 3 fact(s), ships as 9 (narrated in part)"},
		{3, false, true, 2, "redacted span of 3 fact(s), 2 ship"},
		{3, true, false, 4, "narrated from 3 fact(s) as 4 facts"},
		{3, true, false, 1, "narrated from 3 fact(s)"},
	} {
		if got := KindOf(tc.sources, tc.narrated, tc.redacted, tc.ships); got != tc.want {
			t.Errorf("KindOf(%d, %v, %v, %d) = %q, want %q", tc.sources, tc.narrated, tc.redacted, tc.ships, got, tc.want)
		}
	}
}

// A redacted nomination's preview says so, and its kind counts the
// facts it lists.
func TestPreviewNamesARedactedSpan(t *testing.T) {
	root, dbPath := scanEnv(t)
	seedContents(t, dbPath, "proj", clientSpan, "Next step: send the invoice.")
	writeRules(t, root, clientRules)
	res, err := Scan(root, dbPath, newFormLLM(redactNom, hideAcme), time.Now().Add(-2*time.Hour), "", "dan", "test")
	if err != nil || len(res.Nominations) != 1 || !res.Nominations[0].Redacted {
		t.Fatalf("want one redacted nomination: %+v %v", res, err)
	}
	p, err := PreviewNomination(root, dbPath, res.Nominations[0].ID, "dan", "test")
	if err != nil {
		t.Fatal(err)
	}
	if !p.Redacted || p.Distilled || p.Kind() != "redacted span of 2 fact(s)" {
		t.Errorf("preview = redacted %v, kind %q", p.Redacted, p.Kind())
	}
	p.Facts = append(p.Facts, p.Facts[0])
	if p.Kind() != "redacted span of 2 fact(s), ships as 3 (narrated in part)" {
		t.Errorf("kind = %q, want the facts listed counted", p.Kind())
	}
}
