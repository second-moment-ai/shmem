package sharing

import (
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Derivation kinds: how a shared fact was made from the sharer's own
// facts. A fact shared as written has none.
const (
	DerivedDistilled = "distilled" // written from its sources (distill, redact or narrate forms)
	DerivedRedacted  = "redacted"  // a copy of one source with share filters applied
)

// Derivation is what a fact was made from. It is the sharer's private
// provenance: the ids name facts only the sharer can open, so it is
// reported to the fact's owner alone and never travels with a share.
type Derivation struct {
	Kind      string   `json:"kind"`
	SourceIDs []string `json:"source_ids,omitempty"`
}

// DerivationOf reports what f was made from: the facts it was distilled
// from (its distilled_from metadata), or for a filter-redacted copy, the
// fact it stands in for (the ledger's redacted_source, recorded when the
// copy was shared). A redacted copy whose share this root's ledger didn't
// record reports its kind with no sources. A fact shared as written
// reports neither.
func (p Publisher) DerivationOf(f types.Fact) Derivation {
	if df := f.Metadata["distilled_from"]; df != "" {
		return Derivation{Kind: DerivedDistilled, SourceIDs: splitFactIDs(df)}
	}
	if f.Metadata["redacted_by"] == "" {
		return Derivation{}
	}
	d := Derivation{Kind: DerivedRedacted}
	ledger, err := shares.Open(p.Root)
	if err != nil {
		return d
	}
	defer ledger.Close()
	entries, err := ledger.List(shares.Filter{Unit: shares.UnitFact, Selector: string(f.ID), Action: shares.ActionPublish})
	if err != nil {
		return d
	}
	for _, e := range entries {
		if src := e.Refs["redacted_source"]; src != "" {
			d.SourceIDs = []string{src}
			break
		}
	}
	return d
}
