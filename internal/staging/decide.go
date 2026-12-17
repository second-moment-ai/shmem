package staging

import (
	"fmt"
	"github.com/second-moment-ai/shmem/internal/projects"
	"slices"

	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
)

// Discard marks a nomination discarded: the span is marked discarded (the
// same facts are never re-nominated) and the decision is recorded in
// the private log — judgments never leave this machine. A distilled
// fact the scan minted stays in your local store (it is a fact, and
// true); only the nomination dies. Forget is the other way to clear a
// nomination: it leaves no record, so the facts may be nominated again.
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
		return fmt.Errorf("%s is already %s: %w", id, it.Status, ErrNotStaged)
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

// ForgetRequest says which nominations Forget removes: the ones named,
// or with All every one awaiting review, and with Discarded the
// discarded ones too.
type ForgetRequest struct {
	IDs       []string
	All       bool
	Discarded bool
	// DryRun reports what would be forgotten and changes nothing.
	DryRun bool
}

// Forgotten is one nomination Forget removed (or, on a dry run, would).
type Forgotten struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"` // what it was: staged or discarded
}

// ForgetResult reports what Forget did.
type ForgetResult struct {
	Forgotten []Forgotten `json:"forgotten"`
	// MintedDeleted counts the facts the scan wrote for the forgotten
	// nominations (redacted stand-ins, narrations) that were deleted
	// with them; MintedKept, the ones left because a share placed them
	// somewhere or another nomination still names them.
	MintedDeleted int  `json:"minted_deleted"`
	MintedKept    int  `json:"minted_kept"`
	DryRun        bool `json:"dry_run,omitempty"`
	// Warning is set when the nominations were forgotten but deleting
	// their minted facts failed: those facts stay in the user's store.
	Warning string `json:"warning,omitempty"`
}

// Forget removes nominations from staging as if they had never been
// proposed. Where Discard records a no the scan honors for good, Forget
// keeps nothing a scan dedups against: no pending item for a new
// nomination to merge into or for the evaluator to be told is covered,
// and no discarded span to skip. A scan only reads facts that arrived
// since the last one, so the forgotten moments come back when their
// facts are scanned again: a replay (StartReplay) under the rules as
// they then stand.
//
// Only a nomination awaiting review or a discarded one can be
// forgotten. A shared one is left alone and named in the error: its
// row is what keeps a scan from proposing what the target already
// holds, and unsharing is its own verb. Nothing is shared or unshared.
//
// The facts a scan minted for a forgotten nomination (the stand-ins of
// a redaction, a narration's lines, an older nomination's distilled
// fact) exist only to be shared by it, so they are deleted too, unless
// another nomination names them or a share placed them somewhere (the
// project they were minted into doesn't count, shared or not). The
// nomination's source facts are the user's memory and are never
// touched.
//
// Each forgotten nomination is recorded in the private ledger, like a
// discard. Naming ids is all or nothing: one that can't be forgotten
// fails the call before anything changes.
func Forget(pub sharing.Publisher, req ForgetRequest) (ForgetResult, error) {
	res := ForgetResult{DryRun: req.DryRun}
	switch {
	case req.All && len(req.IDs) > 0:
		return res, mark(ErrInvalidRequest, "name nominations to forget, or all of them, not both")
	case !req.All && req.Discarded:
		return res, mark(ErrInvalidRequest, "forgetting discarded nominations in bulk goes with all; to forget one, name it")
	case !req.All && len(req.IDs) == 0:
		return res, mark(ErrInvalidRequest, "name the nominations to forget, or ask for all of them")
	}
	ib, err := OpenAt(pub.Loc())
	if err != nil {
		return res, err
	}
	defer ib.Close()
	items, err := ib.List("")
	if err != nil {
		return res, err
	}

	var going []Item
	if req.All {
		for _, it := range items {
			if it.Status == StatusStaged || (req.Discarded && it.Status == StatusDiscarded) {
				going = append(going, it)
			}
		}
	} else {
		byID := make(map[string]Item, len(items))
		for _, it := range items {
			byID[it.ID] = it
		}
		seen := map[string]bool{}
		for _, id := range req.IDs {
			if seen[id] {
				continue
			}
			seen[id] = true
			it, ok := byID[id]
			if !ok {
				return res, mark(ErrNominationNotFound, "nomination %s not found", id)
			}
			if it.Status != StatusStaged && it.Status != StatusDiscarded {
				return res, mark(ErrNotStaged, "%s is already shared, so it can't be forgotten; unshare_facts (shmem unshare) pulls a share back", id)
			}
			going = append(going, it)
		}
	}

	// What the forgotten nominations minted, less what anything staying
	// still names.
	gone := make(map[string]bool, len(going))
	ids := make([]string, 0, len(going))
	for _, it := range going {
		gone[it.ID] = true
		ids = append(ids, it.ID)
		res.Forgotten = append(res.Forgotten, Forgotten{ID: it.ID, Title: it.Title, Status: it.Status})
	}
	held := map[string]bool{}
	for _, it := range items {
		if gone[it.ID] {
			continue
		}
		for _, id := range it.SourceIDs {
			held[id] = true
		}
		for _, id := range it.ShipIDs {
			held[id] = true
		}
		held[it.DistilledID], held[it.PlacedID] = true, true
	}
	var minted []string
	seenMinted := map[string]bool{}
	for _, it := range going {
		for _, id := range append(standIns(it), it.DistilledID) {
			if id == "" || seenMinted[id] {
				continue
			}
			seenMinted[id] = true
			if held[id] {
				res.MintedKept++
			} else {
				minted = append(minted, id)
			}
		}
	}
	if req.DryRun || len(going) == 0 {
		// Count as the real run would: a minted fact a share placed
		// somewhere stays.
		shared, err := pub.SharedElsewhere(minted)
		if err != nil {
			return res, err
		}
		res.MintedKept += len(shared)
		res.MintedDeleted = len(minted) - len(shared)
		return res, nil
	}

	// Rows first: a nomination left pointing at deleted facts could not
	// be shared, while a minted fact that outlives its nomination is
	// only clutter, and reported.
	if err := ib.Remove(ids); err != nil {
		return ForgetResult{}, err
	}
	if ledger, lerr := shares.OpenAt(pub.Loc()); lerr == nil {
		for _, it := range going {
			_, _ = ledger.Append(shares.Entry{
				ActorUser:  pub.ActorUser,
				ActorAgent: pub.ActorAgent,
				Action:     shares.ActionNominationForget,
				Unit:       shares.UnitFact,
				Selector:   it.ID,
				SourceIDs:  it.SourceIDs,
				Refs:       map[string]string{"title": it.Title, "rule": it.Rule, "was": it.Status},
			})
		}
		ledger.Close()
	}
	deleted, kept, err := pub.DeleteUnshared(minted)
	res.MintedDeleted = len(deleted)
	res.MintedKept += len(kept)
	if err != nil {
		res.Warning = fmt.Sprintf("the nominations are forgotten, but %d of the %d facts written for them could not be deleted: %v",
			len(minted)-len(deleted)-len(kept), len(minted), err)
	}
	return res, nil
}

// Restage returns a shared (or auto-shared) nomination to review after
// what sharing it placed was unshared: the undo of a share, so the nomination can be
// shared again (elsewhere, say) or discarded. A nomination that isn't
// shared is left alone.
func Restage(root, id string) error {
	ib, err := Open(root)
	if err != nil {
		return err
	}
	defer ib.Close()
	it, err := ib.Get(id)
	if err != nil {
		return err
	}
	if it.Status != StatusShared && it.Status != StatusAutoShared {
		return mark(ErrNotStaged, "%s is %s, not shared", id, it.Status)
	}
	if err := ib.SetStatus(id, StatusStaged, it.DistilledID); err != nil {
		return err
	}
	if err := ib.SetPlaced(id, ""); err != nil {
		return err
	}
	// Shared before reads were left out of nominations, it can hold them
	// and ship text written from them: back in review, the reads pass
	// (FixReadNominations), which reads only nominations in review, has
	// to see it.
	return ib.reopenReadsPass()
}

// Placement is what a share of a nomination placed, for the private
// log: the facts it placed, the target, and who shared it.
type Placement struct {
	FactIDs               []string
	Target                string
	ActorUser, ActorAgent string
}

// ResolveNomination marks a nomination shared after a manual share, so
// status stops listing it, recording the first fact the share placed,
// and logs the share privately with the nomination's title.
// Accepts the nomination id, the distilled fact id, one of the facts a
// redacted or narrated nomination minted to ship (a stand-in or a
// narrated line), or any span member id; missing rows are fine (facts shared outside any nomination). A span member id resolves only a nomination
// aimed at one of targets (or unaimed) when targets are given: the same
// span may be staged once per target, and sharing it to one must not
// close another's.
func ResolveNomination(root, id string, placed Placement, targets ...string) {
	ib, err := Open(root)
	if err != nil {
		return
	}
	defer ib.Close()
	items, err := ib.List(StatusStaged)
	if err != nil {
		return
	}
	resolve := func(it Item) {
		ib.SetStatus(it.ID, StatusShared, it.DistilledID)
		if len(placed.FactIDs) > 0 {
			ib.SetPlaced(it.ID, placed.FactIDs[0])
		}
		logNominationShare(root, it, placed)
	}
	for _, it := range items {
		if it.ID == id || it.DistilledID == id || slices.Contains(standIns(it), id) {
			resolve(it)
			return
		}
		if aim := it.Aim(); aim != "" && len(targets) > 0 && !slices.Contains(targets, aim) {
			continue
		}
		if slices.Contains(it.SourceIDs, id) {
			resolve(it)
			return
		}
	}
}

// logNominationShare records a nomination's share in the private log,
// with its title, so your own share history can show the headline the
// scan wrote rather than the first line of the span's first fact. Like
// a discard, it is never replicated to readers. Best effort: the share has
// already happened, and a missing entry only costs the title.
func logNominationShare(root string, it Item, placed Placement) {
	if it.Title == "" || len(placed.FactIDs) == 0 {
		return
	}
	_, _ = shares.AppendUnder(root, shares.Entry{
		ActorUser:  placed.ActorUser,
		ActorAgent: placed.ActorAgent,
		Action:     shares.ActionNominationShare,
		Unit:       shares.UnitNomination,
		Selector:   it.ID,
		Target:     placed.Target,
		SourceIDs:  placed.FactIDs,
		Refs:       map[string]string{"title": it.Title, "rule": it.Rule},
	})
}

// ResolveNominationID looks up a pending nomination by n- id and
// returns the fact ids sharing it means — the distilled fact when the
// scan minted one, else the span — plus where it is aimed: the target
// the user chose for it, else the one the matched rule pre-aimed it at
// ("" = default target).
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
		return nil, "", mark(ErrNotStaged, "%s is already %s", id, it.Status)
	}
	if it.NeedsRewrite() {
		return nil, "", mark(ErrNotStaged, "%s is being rewritten without the reads it held (an agent asking shmem for memory), which are never shared; the next scan writes it again, then it can be shared", id)
	}
	return it.Shipping(), it.Aim(), nil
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

// BackfillShareTitles logs, for each nomination shared before shares
// were logged with their titles, the nomination-share entry a share
// writes now (see logNominationShare), so your share history titles
// older shares too. Staging keeps every shared nomination, with its
// title and what it shipped. A nomination that already has an entry is
// left alone, so it is safe to run again. One shared unaimed is logged
// with no target: where it went is not recorded, and readers match it
// by its facts alone. A share whose placed facts differ from what this
// logs (part of the span left out at share time) keeps its first-line
// title. Returns how many entries it wrote.
func BackfillShareTitles(root string) (int, error) {
	if !Exists(projects.LocationOf(root)) {
		return 0, nil // no staging: nothing was ever nominated here
	}
	ib, err := Open(root)
	if err != nil {
		return 0, err
	}
	var shared []Item
	for _, status := range []string{StatusShared, StatusAutoShared} {
		items, err := ib.List(status)
		if err != nil {
			ib.Close()
			return 0, err
		}
		shared = append(shared, items...)
	}
	ib.Close()
	if len(shared) == 0 {
		return 0, nil
	}
	ledger, err := shares.Open(root)
	if err != nil {
		return 0, err
	}
	defer ledger.Close()
	logged, err := ledger.List(shares.Filter{Action: shares.ActionNominationShare})
	if err != nil {
		return 0, err
	}
	have := map[string]bool{}
	for _, e := range logged {
		have[e.Selector] = true
	}
	n := 0
	for _, it := range shared {
		if it.Title == "" || have[it.ID] {
			continue
		}
		// What the share placed: what the nomination ships, unless the
		// fact recorded as placed is not among it, in which case the
		// share was edited and placed that one fact instead.
		placed := it.Shipping()
		if it.PlacedID != "" && !slices.Contains(placed, it.PlacedID) {
			placed = []string{it.PlacedID}
		}
		if _, err := ledger.Append(shares.Entry{
			Timestamp: it.Touched(),
			Action:    shares.ActionNominationShare,
			Unit:      shares.UnitNomination,
			Selector:  it.ID,
			Target:    it.Target,
			SourceIDs: placed,
			Refs:      map[string]string{"title": it.Title, "rule": it.Rule},
			Note:      "backfilled from staging",
		}); err != nil {
			return n, err
		}
		n++
	}
	return n, nil
}
