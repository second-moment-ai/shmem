package sharing

import (
	"slices"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Derivation kinds: how a shared fact was made from the sharer's own
// facts. A fact shared as written has none.
const (
	DerivedDistilled = "distilled" // written from its sources (distill, redact or narrate forms)
	DerivedRedacted  = "redacted"  // a copy of one source with share filters applied
	DerivedEdited    = "edited"    // a revision of one source, edited by hand when it was shared
)

// An edited share names the one fact it stands in for under
// types.MetaEditedFrom (read with types.EditedFrom, which also accepts
// the legacy edited_from): a share given edited text ships a new fact,
// which carries it beside its distilled_from. It is the sharer's own
// bookkeeping and never travels with the fact (the wire metadata
// allowlist leaves it out).

// Derivation is what a fact was made from. It is the sharer's private
// provenance: the ids name facts only the sharer can open, so it is
// reported to the fact's owner alone and never travels with a share.
type Derivation struct {
	Kind      string   `json:"kind"`
	SourceIDs []string `json:"source_ids,omitempty"`
	// Deleted lists the sources no longer in the owner's root: deleted
	// since the share was made (see Absent).
	Deleted []string `json:"deleted,omitempty"`
}

// Absent returns the ids, in order, that name no fact in this root. A
// share's sources are its owner's own facts, so on the owner's server
// root an absent source is one deleted since.
func (p Publisher) Absent(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil)
	if err != nil {
		return nil
	}
	defer memDB.Close()
	var out []string
	for _, id := range ids {
		if f, err := memDB.Store.Get(types.FactID(id)); err == nil && f == nil {
			out = append(out, id)
		}
	}
	return out
}

// DerivationOf reports what f was made from: the facts it was distilled
// from (its distilled_from metadata; kind edited when f is a revision of
// one fact, edited as it was shared), or for a filter-redacted copy, the
// fact it stands in for (the ledger's redacted_source, recorded when the
// copy was shared). A redacted copy whose share this root's ledger didn't
// record reports its kind with no sources. A fact shared as written
// reports neither.
func (p Publisher) DerivationOf(f types.Fact) Derivation {
	if df := f.Metadata["distilled_from"]; df != "" {
		d := Derivation{Kind: DerivedDistilled, SourceIDs: splitFactIDs(df)}
		// A revision of one fact is an edited copy of it; an edited
		// distillation is still written from its sources.
		if from := types.EditedFrom(f.Metadata); from != "" && slices.Equal(d.SourceIDs, []string{from}) {
			d.Kind = DerivedEdited
		}
		return d
	}
	if f.Metadata["redacted_by"] == "" {
		return Derivation{}
	}
	d := Derivation{Kind: DerivedRedacted}
	if src := p.redactedSource(f.ID); src != "" {
		d.SourceIDs = []string{src}
	}
	return d
}

// redactedSource is the fact a filter-redacted copy stands in for, as
// the ledger recorded when the copy was shared, or "".
func (p Publisher) redactedSource(id types.FactID) string {
	ledger, err := shares.Open(p.Root)
	if err != nil {
		return ""
	}
	defer ledger.Close()
	entries, err := ledger.List(shares.Filter{Unit: shares.UnitFact, Selector: string(id), Action: shares.ActionPublish})
	if err != nil {
		return ""
	}
	for _, e := range entries {
		if src := e.Refs["redacted_source"]; src != "" {
			return src
		}
	}
	return ""
}

// EditedFrom is the fact an edit of f stands in for: f itself, unless f
// is a copy that shipped in another fact's place, whose edit is a
// revision of that original: an edited copy (types.EditedFrom), a copy
// the share filters redacted (the ledger's redacted_source), or a
// redacted nomination's stand-in. So amending a copy keeps the original
// linked to what its target holds.
func (p Publisher) EditedFrom(f types.Fact) string {
	if from := types.EditedFrom(f.Metadata); from != "" {
		return from
	}
	if from := standInSource(f); from != "" {
		return from
	}
	if f.Metadata[redactedByKey] != "" {
		if d := p.redactedSource(f.ID); d != "" {
			return d
		}
	}
	return string(f.ID)
}

// Shipped forms: how a fact reached a target.
const (
	ShippedUnchanged = "unchanged" // the fact itself, under its own id
	ShippedRedacted  = "redacted"  // a stand-in with share filters applied
	ShippedEdited    = "edited"    // a revision of it, edited by hand when it was shared
	ShippedNarrated  = "narrated"  // a narrated record written from it (linked by its first line)
	ShippedDistilled = "distilled" // a fact distilled from it
)

// MetaNarratedFrom names the one fact a narration line narrates (see
// Publisher.MintNarrated).
const MetaNarratedFrom = "narrated_from"

// shareKey identifies one share act into one target: its ledger entries
// share the event ref.
func shareKey(e shares.Entry) string {
	return e.Target + "\x00" + e.Refs["event"]
}

// Shipped is one fact that reached a target on behalf of an original:
// the original itself, its stand-in, or a line written from it.
type Shipped struct {
	Target string `json:"target"`
	FactID string `json:"fact_id"`
	Form   string `json:"form"`
}

// ShippedAs lists where factID, one of this root's own facts, reached
// and under which id, from the active shares in the ledger. A share
// that rewrote the fact (redaction, a collapsed tool call, scrubbed
// paths, narration, an edit) placed a different fact, so a teammate
// holds that id, never the original's; this is the only place the two
// are tied together. Facts no longer placed in their target are left out.
func (p Publisher) ShippedAs(factID string) []Shipped {
	ledger, err := shares.Open(p.Root)
	if err != nil {
		return nil
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		return nil
	}
	var out []Shipped
	var others []shares.Entry
	own := map[string]bool{} // target+event where the fact shipped as itself or a stand-in
	for _, e := range active {
		if e.Unit != shares.UnitFact {
			continue
		}
		switch {
		case e.Selector == factID:
			out = append(out, Shipped{Target: e.Target, FactID: e.Selector, Form: ShippedUnchanged})
			own[shareKey(e)] = true
		case e.Refs["redacted_source"] == factID:
			out = append(out, Shipped{Target: e.Target, FactID: e.Selector, Form: ShippedRedacted})
			own[shareKey(e)] = true
		default:
			others = append(others, e)
		}
	}
	// Edited copies name their fact in edited_from; distilled facts and
	// narration lines name their sources in distilled_from. A narrated
	// record is linked once per share: by this fact's own first line
	// (narrated_from), else by the share's first narrated line that names
	// it in distilled_from (lines from before narrated_from, or a record
	// that gave this fact no line of its own). Every line of a span
	// names the whole span, so in a share that shipped this fact as
	// itself or a stand-in, its narrated neighbours aren't its narration.
	if len(others) > 0 {
		if memDB, err := db.Open(p.DBPath, llm.NewMockLLM(), nil); err == nil {
			type pick struct {
				e     shares.Entry
				index int
			}
			named, anyLine := map[string]pick{}, map[string]pick{}
			var order []string
			for _, e := range others {
				f, err := memDB.Store.Get(types.FactID(e.Selector))
				if err != nil || f == nil {
					continue
				}
				if types.EditedFrom(f.Metadata) == factID {
					// A revision shared in its place, by the share that
					// minted it or by a later one sharing the copy itself.
					out = append(out, Shipped{Target: e.Target, FactID: e.Selector, Form: ShippedEdited})
					continue
				}
				if !slices.Contains(splitFactIDs(f.Metadata["distilled_from"]), factID) {
					continue
				}
				if !types.IsNarrated(*f) {
					out = append(out, Shipped{Target: e.Target, FactID: e.Selector, Form: ShippedDistilled})
					continue
				}
				key := shareKey(e)
				if own[key] {
					continue
				}
				candidate := pick{e: e, index: slices.Index(e.SourceIDs, e.Selector)}
				better := func(m map[string]pick) bool {
					cur, ok := m[key]
					return !ok || (candidate.index >= 0 && (cur.index < 0 || candidate.index < cur.index))
				}
				if _, seen := anyLine[key]; !seen {
					order = append(order, key)
				}
				if better(anyLine) {
					anyLine[key] = candidate
				}
				if f.Metadata[MetaNarratedFrom] == factID && better(named) {
					named[key] = candidate
				}
			}
			for _, key := range order {
				p, ok := named[key]
				if !ok {
					p = anyLine[key]
				}
				out = append(out, Shipped{Target: p.e.Target, FactID: p.e.Selector, Form: ShippedNarrated})
			}
			memDB.Close()
		}
	}
	// The ledger says what was shared; memberships say what is still
	// placed. A span unshared through another of its members leaves
	// this fact's entry standing in the ledger.
	if len(out) == 0 {
		return nil
	}
	ids := make([]string, len(out))
	for i, s := range out {
		ids[i] = s.FactID
	}
	memberships, err := p.sharesOfAll(ids)
	if err != nil {
		return nil
	}
	var placed []Shipped
	for _, s := range out {
		for _, m := range memberships[s.FactID] {
			if m.Project == s.Target {
				placed = append(placed, s)
				break
			}
		}
	}
	return placed
}
