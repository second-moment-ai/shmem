package staging

import (
	"fmt"

	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Preview is the reviewable content of a staged nomination: the metadata
// a reviewer needs, plus the exact fact(s) sharing it would publish — the
// distilled fact, or the verbatim span. Author review is the whole safety
// story for distillation, so this is the pre-share read every surface
// exposes (CLI `share show <n-id>`, the share_show agent tool) instead of
// forcing a trip through staging.db.
type Preview struct {
	ID          string       `json:"id"`
	Title       string       `json:"title"`
	Rule        string       `json:"rule"`
	Target      string       `json:"target"` // where it is aimed (Item.Aim), "" = default at share time
	Status      string       `json:"status"` // staged / shared / discarded / auto_shared
	Distilled   bool         `json:"distilled"`
	Redacted    bool         `json:"redacted"`               // ships its span with redacted stand-ins
	NarratedWhy string       `json:"narrated_why,omitempty"` // why a narrated nomination is narrated
	SourceCount int          `json:"source_count"`
	Facts       []types.Fact `json:"facts"`             // what would ship, post-redaction
	Dropped     []string     `json:"dropped,omitempty"` // fact ids a drop rule would block from shipping
}

// PreviewNomination resolves a staged nomination to what sharing it would
// publish. It reuses the same resolution as sharing (distilled fact when
// present, else the source span) so the preview is exactly what ships.
func PreviewNomination(root, dbPath, nomID, actorUser, actorAgent string) (Preview, error) {
	return PreviewNominationWith(sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: actorUser, ActorAgent: actorAgent}, nomID)
}

// PreviewNominationWith is PreviewNomination for the workspace pub names.
func PreviewNominationWith(pub sharing.Publisher, nomID string) (Preview, error) {
	return PreviewNominationTo(pub, nomID, "")
}

// PreviewNominationTo is PreviewNominationWith against target instead of
// the nomination's own aim: what sharing it there (share_facts' to)
// would publish, under that target's share filters. "" keeps the aim.
func PreviewNominationTo(pub sharing.Publisher, nomID, target string) (Preview, error) {
	root := pub.Root
	ib, err := Open(root)
	if err != nil {
		return Preview{}, err
	}
	it, err := ib.Get(nomID)
	ib.Close()
	if err != nil {
		return Preview{}, err
	}

	facts, err := pub.LoadFacts(it.Shipping())
	if err != nil {
		return Preview{}, fmt.Errorf("loading nomination content: %w", err)
	}

	// Show what would actually SHIP, not the raw facts: apply the same
	// share-filters Share would, against the target this nomination is
	// aimed at (its pre-aimed target, else the default). Redactions then
	// appear in the preview and a fact a drop rule would block is flagged
	// rather than shown as shippable. Best-effort: if the filters can't be
	// loaded we fall back to the raw facts rather than hide the content.
	if target == "" {
		target = it.Aim()
	}
	if target == "" {
		if cfg, cerr := LoadRulesConfigFor(pub); cerr == nil {
			target = cfg.DefaultTarget()
		}
	}
	if cfg, cerr := LoadRulesConfigFor(pub); cerr == nil {
		pub.CollapseTools = cfg.CollapseTools(it.Rule, it.Project)
		pub.ScrubPaths = true
	} else {
		pub.CollapseTools, pub.ScrubPaths = true, true
	}
	var dropped []string
	if shipped, drops, ferr := pub.PreviewShip(facts, target); ferr == nil {
		facts, dropped = shipped, drops
	}

	return Preview{
		ID:          it.ID,
		Title:       it.Title,
		Rule:        it.Rule,
		Target:      it.Aim(),
		Status:      it.Status,
		Distilled:   it.Narrated(),
		Redacted:    it.Redacted(),
		NarratedWhy: narratedWhy(it, it.NarratedWhy),
		SourceCount: len(it.SourceIDs),
		Facts:       facts,
		Dropped:     dropped,
	}, nil
}

// Kind words what the nomination ships (see KindOf), counting the
// facts the preview lists: what ships after the share filters, which
// can be fewer than the span (a drop rule) or more (a fact shipped as
// several narrated lines).
func (p Preview) Kind() string {
	return KindOf(p.SourceCount, p.Distilled, p.Redacted, len(p.Facts))
}
