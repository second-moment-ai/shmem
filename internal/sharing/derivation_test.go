package sharing

import (
	"reflect"
	"testing"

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

	src, err := p.LoadFacts([]string{string(ids[1])})
	if err != nil || len(src) != 1 {
		t.Fatalf("load: %v", err)
	}
	line, err := p.MintNarrated(src[0], types.SourceUser, "They agreed on the plan.", src[0].Timestamp, []string{string(ids[1])}, nil)
	if err != nil {
		t.Fatal(err)
	}
	p.CollapseTools = false
	if _, err := p.Share([]string{string(line)}, "team-memories"); err != nil {
		t.Fatalf("share narration: %v", err)
	}
	if got, want := p.ShippedAs(string(ids[1])), []Shipped{{"team-memories", string(line), ShippedNarrated}}; !reflect.DeepEqual(got, want) {
		t.Errorf("narrated: got %+v, want %+v", got, want)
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
