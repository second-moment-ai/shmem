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
