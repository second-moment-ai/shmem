package staging

import (
	"testing"
	"time"
)

// A draft that a later scan grew (UpdateSpan bumps modified, not
// created) must be re-offered by the ambient delivery cursor even after
// its first delivery — otherwise the agent never hears the draft
// changed.
func TestDeltaSinceReoffersGrownDraft(t *testing.T) {
	root := t.TempDir()
	ib, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	created := time.Now().Add(-time.Hour)
	if _, err := ib.Add(Item{ID: "n-1", Created: created, Title: "draft", SourceIDs: []string{"f1"}, Status: StatusStaged}); err != nil {
		t.Fatal(err)
	}
	ib.Close()

	// The agent was already told about it at delivery time.
	delivered := time.Now().Add(-30 * time.Minute)
	d, err := DeltaSince(root, delivered)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Drafts) != 0 {
		t.Fatalf("a draft older than the delivery cursor must not re-appear: %+v", d.Drafts)
	}

	// A later scan merges more facts in, bumping modified past delivery.
	ib, _ = Open(root)
	if err := ib.UpdateSpan("n-1", []string{"f1", "f2"}); err != nil {
		t.Fatal(err)
	}
	ib.Close()

	d, err = DeltaSince(root, delivered)
	if err != nil {
		t.Fatal(err)
	}
	if len(d.Drafts) != 1 {
		t.Fatalf("a grown draft must be re-offered to the agent: %+v", d.Drafts)
	}
}
