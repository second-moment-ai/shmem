package sharing

import (
	"errors"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"

	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/types"
)

func TestDerivationOf(t *testing.T) {
	root := t.TempDir()
	p := Publisher{Root: root}

	distilled := types.Fact{ID: "d1", Metadata: map[string]string{"distilled_from": "s1, s2"}}
	if got := p.DerivationOf(distilled); got.Kind != DerivedDistilled || !reflect.DeepEqual(got.SourceIDs, []string{"s1", "s2"}) {
		t.Errorf("distilled: %+v", got)
	}

	raw := types.Fact{ID: "r1", Metadata: map[string]string{"kind": "decision"}}
	if got := p.DerivationOf(raw); got.Kind != "" || got.SourceIDs != nil {
		t.Errorf("shared as written: %+v", got)
	}

	redacted := types.Fact{ID: "c1", Metadata: map[string]string{"redacted_by": "share-filter"}}
	if got := p.DerivationOf(redacted); got.Kind != DerivedRedacted || got.SourceIDs != nil {
		t.Errorf("redacted, unrecorded: %+v", got)
	}
	if _, err := shares.AppendUnder(root, shares.Entry{
		ActorUser: "alice", Action: shares.ActionPublish, Unit: shares.UnitFact, Selector: "c1",
		Target: "team", SourceIDs: []string{"c1"}, Refs: map[string]string{"redacted_source": "orig"},
	}); err != nil {
		t.Fatal(err)
	}
	if got := p.DerivationOf(redacted); got.Kind != DerivedRedacted || !reflect.DeepEqual(got.SourceIDs, []string{"orig"}) {
		t.Errorf("redacted, recorded: %+v", got)
	}
}

// ShippedAs ties an original to what reached each target: itself when it
// shipped unchanged, its stand-in when a share rewrote it, and the lines
// narrated from it; and stops naming a fact once it's unshared.
func TestShippedAs(t *testing.T) {
	p, ids := newTestPublisher(t)
	tool := insertToolFact(t, p, "[Bash] git log -1\ncommit abc123")
	p.CollapseTools = true
	res, err := p.Share([]string{string(ids[0]), string(tool)}, "team-memories")
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	standIn := res.FactIDs[1]
	grantProject(t, "team-memories")

	if got, want := p.ShippedAs(string(ids[0])), []Shipped{{"team-memories", string(ids[0]), ShippedUnchanged}}; !reflect.DeepEqual(got, want) {
		t.Errorf("unchanged: got %+v, want %+v", got, want)
	}
	if got, want := p.ShippedAs(string(tool)), []Shipped{{"team-memories", standIn, ShippedRedacted}}; !reflect.DeepEqual(got, want) {
		t.Errorf("collapsed: got %+v, want %+v", got, want)
	}

	// A narrated record: every line names the whole span, and the record
	// is linked once, by its first line.
	src, err := p.LoadFacts([]string{string(ids[1])})
	if err != nil || len(src) != 1 {
		t.Fatalf("load: %v", err)
	}
	span := []string{string(ids[1])}
	line1, err := p.MintNarrated(src[0], types.SourceUser, "They agreed on the plan.", src[0].Timestamp, span, nil)
	if err != nil {
		t.Fatal(err)
	}
	line2, err := p.MintNarrated(src[0], types.SourceLLM, "Agent wrote it down.", src[0].Timestamp, span, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.CollapseTools = false
	if _, err := p.Share([]string{string(line1), string(line2)}, "team-memories"); err != nil {
		t.Fatalf("share narration: %v", err)
	}
	if got, want := p.ShippedAs(string(ids[1])), []Shipped{{"team-memories", string(line1), ShippedNarrated}}; !reflect.DeepEqual(got, want) {
		t.Errorf("narrated: got %+v, want %+v (one link per target, the record's first line)", got, want)
	}

	// A distilled fact names its sources too, but isn't narration.
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		t.Fatal(err)
	}
	distilled, err := memDB.InsertFact(types.Fact{
		ID: types.NewFactID(), Content: "# Burst clamp\n\nClamp to Burst, not Refill.", Source: types.SourceLLM,
		Timestamp: time.Now(), CallerUser: "dan", Metadata: map[string]string{"distilled_from": string(ids[0])},
	})
	if err != nil {
		t.Fatal(err)
	}
	memDB.Save()
	memDB.Close()
	if _, err := p.Share([]string{string(distilled)}, "team-memories"); err != nil {
		t.Fatalf("share distilled: %v", err)
	}
	if got := p.ShippedAs(string(ids[0])); !slices.Contains(got, Shipped{"team-memories", string(distilled), ShippedDistilled}) {
		t.Errorf("distilled: got %+v, want an entry for %s marked distilled", got, distilled)
	}

	if _, err := p.Unshare([]string{standIn}, "team-memories"); err != nil {
		t.Fatalf("unshare: %v", err)
	}
	if got := p.ShippedAs(string(tool)); len(got) != 0 {
		t.Errorf("after unshare: got %+v, want nothing", got)
	}
	if got := p.ShippedAs("never-shared"); got != nil {
		t.Errorf("never shared: got %+v", got)
	}
}

// A fact that isn't in the root is ErrFactNotFound, which callers tell
// apart from a failure to read the store.
func TestVisibilityOfMissingFact(t *testing.T) {
	p, _ := newTestPublisher(t)
	if _, err := p.VisibilityOf("00000000-0000-4000-8000-000000000000"); !errors.Is(err, ErrFactNotFound) {
		t.Errorf("VisibilityOf(missing) = %v, want ErrFactNotFound", err)
	}
}

// In a share where only part of a span was narrated, a fact that shipped
// as itself gets no narrated link, and the narrated fact's link is its
// own first line, not the share's first fact.
func TestShippedAsPartlyNarrated(t *testing.T) {
	p, ids := newTestPublisher(t)
	src, err := p.LoadFacts([]string{string(ids[1])})
	if err != nil || len(src) != 1 {
		t.Fatalf("load: %v", err)
	}
	span := []string{string(ids[0]), string(ids[1])}
	l1, err := p.MintNarrated(src[0], types.SourceUser, "They chose the burst clamp.", src[0].Timestamp, span, nil)
	if err != nil {
		t.Fatal(err)
	}
	l2, err := p.MintNarrated(src[0], types.SourceLLM, "Agent confirmed it.", src[0].Timestamp, span, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Share([]string{string(ids[0]), string(l1), string(l2)}, "team-memories"); err != nil {
		t.Fatalf("share: %v", err)
	}
	grantProject(t, "team-memories")
	if got, want := p.ShippedAs(string(ids[0])), []Shipped{{"team-memories", string(ids[0]), ShippedUnchanged}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the fact shipped as itself: got %+v, want %+v", got, want)
	}
	if got, want := p.ShippedAs(string(ids[1])), []Shipped{{"team-memories", string(l1), ShippedNarrated}}; !reflect.DeepEqual(got, want) {
		t.Errorf("the narrated fact: got %+v, want %+v (its own first line, not the share's first fact)", got, want)
	}
}
