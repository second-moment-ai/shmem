package staging

import (
	"fmt"
	"slices"

	"github.com/second-moment-ai/shmem/internal/shares"
)

// Discard marks a nomination discarded: the span is marked discarded (the
// same facts are never re-nominated) and the decision is recorded in
// the private log — judgments never leave this machine. A distilled
// fact the scan minted stays in your local store (it is a fact, and
// true); only the nomination dies.
func Discard(root, id, actorUser, actorAgent string) error {
	ib, err := Open(root)
	if err != nil {
		return err
	}
	defer ib.Close()
	it, err := ib.Get(id)
	if err != nil {
		return err
	}
	if it.Status != StatusStaged {
		return fmt.Errorf("%s is already %s", id, it.Status)
	}
	if err := ib.SetStatus(id, StatusDiscarded, it.DistilledID); err != nil {
		return err
	}

	_, err = shares.AppendUnder(root, shares.Entry{
		ActorUser:  actorUser,
		ActorAgent: actorAgent,
		Action:     shares.ActionNominationDiscard,
		Unit:       shares.UnitFact,
		Selector:   id,
		SourceIDs:  it.SourceIDs,
		Refs:       map[string]string{"title": it.Title, "rule": it.Rule},
	})
	return err
}

// ResolveNomination marks a nomination shared after a manual share, so
// status stops listing it, recording placed, the fact the share placed.
// Accepts the nomination id, the distilled fact id, one of the facts a
// redacted or narrated nomination minted to ship (a stand-in or a
// narrated line), or any span member id; missing rows are fine (facts shared outside any nomination). A span member id resolves only a nomination
// aimed at one of targets (or unaimed) when targets are given: the same
// span may be staged once per target, and sharing it to one must not
// close another's.
func ResolveNomination(root, id, placed string, targets ...string) {
	ib, err := Open(root)
	if err != nil {
		return
	}
	defer ib.Close()
	items, err := ib.List(StatusStaged)
	if err != nil {
		return
	}
	for _, it := range items {
		if it.ID == id || it.DistilledID == id || slices.Contains(standIns(it), id) {
			ib.SetStatus(it.ID, StatusShared, it.DistilledID)
			ib.SetPlaced(it.ID, placed)
			return
		}
		if it.Target != "" && len(targets) > 0 && !slices.Contains(targets, it.Target) {
			continue
		}
		for _, src := range it.SourceIDs {
			if src == id {
				ib.SetStatus(it.ID, StatusShared, it.DistilledID)
				ib.SetPlaced(it.ID, placed)
				return
			}
		}
	}
}

// ResolveNominationID looks up a pending nomination by n- id and
// returns the fact ids sharing it means — the distilled fact when the
// scan minted one, else the span — plus the target the matched rule
// pre-aimed it at ("" = default target).
func ResolveNominationID(root, id string) (factIDs []string, target string, err error) {
	ib, err := Open(root)
	if err != nil {
		return nil, "", err
	}
	defer ib.Close()
	it, err := ib.Get(id)
	if err != nil {
		return nil, "", err
	}
	if it.Status != StatusStaged {
		return nil, "", fmt.Errorf("%s is already %s", id, it.Status)
	}
	return it.Shipping(), it.Target, nil
}

// NominationCollapsesTools reports whether sharing nomination id ships
// its tool calls without their output, as its rule says (see
// RulesConfig.CollapseTools). When the nomination or the rules can't be
// read it collapses: leaving output out is the safe side.
func NominationCollapsesTools(root, id string) bool {
	ib, err := Open(root)
	if err != nil {
		return true
	}
	it, err := ib.Get(id)
	ib.Close()
	if err != nil {
		return true
	}
	cfg, err := LoadRulesConfig(root)
	if err != nil {
		return true
	}
	return cfg.CollapseTools(it.Rule, it.Project)
}
