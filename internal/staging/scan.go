package staging

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/distill"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/shares"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Scan is the one nomination pass every surface shares (the CLI verb,
// the session-end hook, agent tools): gather facts since the cursor,
// evaluate against the rules (and never-rules), and produce
// NOMINATIONS — a span of existing facts to share as-is, or one new
// fact minted on the spot (the only time content is generated): the
// span with the parts that can't go replaced by placeholders, or, when
// that won't do, a record of what happened.
// Deduplicated against everything that already exists, per target — a
// moment matching rules aimed at two targets is delivered to both:
//
//   - overlap with a discarded span          → skipped (the user said no)
//   - overlap with a pending nomination for
//     the same target                        → merged into it (span
//     union, minted again in the stricter
//     form, and partitioned again among the
//     targets of a moment nominated for
//     several)
//   - everything already shared to the
//     same target                            → skipped
//
// An unaimed nomination or pending item has no target yet, so it
// matches any target.
//
// Rules in share mode share their nominations immediately — loudly:
// every auto-share returns in the result for the caller to announce,
// lands in the log, and shows in status. A failed auto-share (e.g. a
// drop share-filter) fails closed: the nomination stays pending with a
// note. A history replay is the exception: its share-mode matches are
// staged for review unless it was started with auto-share (see
// ReplayState).
// scanWindow bounds the raw facts a single pass pulls since the cursor,
// before GatherFacts filters derived kinds and foreign replicas out. It
// is also the window ShouldScan's gate probes, so the gate asks exactly
// the question the scan answers: does the window hold enough new
// capture-plane facts to be worth an LLM call.
const scanWindow = 400

// maxRawChars caps what a nomination ships verbatim. A longer span is
// trimmed by a redaction that leaves its noise (tool output, logs, long
// diffs) out with [omitted], or, failing that, narrated.
const maxRawChars = 8000

// maxUnreadableRun is how many windows in a row a scan skips for an
// unreadable answer before it stops skipping (see ScanWith).
const maxUnreadableRun = 2

type ScanResult struct {
	Evaluated   int         `json:"evaluated"`
	Nominations []NomInfo   `json:"nominations,omitempty"`
	Updated     []NomInfo   `json:"updated,omitempty"`
	AutoShared  []AutoShare `json:"auto_shared,omitempty"`
	// Blocked lists nomination IDs whose auto-share failed closed; they
	// stay pending with a note for review.
	Blocked []string `json:"blocked,omitempty"`
	// More says facts are waiting past this pass's window, for the
	// next scan to take up.
	More bool `json:"more,omitempty"`
	// Replay is the replay this pass took a window of, as it stands
	// after it (see StartReplay).
	Replay *ReplayState `json:"replay,omitempty"`
	// replayErr is the failure to save that window's progress, which
	// ScanReplaySegment returns.
	replayErr error
	// Warnings surfaces rule problems the scan routed around — e.g. a
	// rule aiming at a target the remote doesn't know, whose
	// nominations were staged unaimed instead of dead on arrival.
	Warnings []string `json:"warnings,omitempty"`
}

// NomInfo names one nomination the scan produced or updated.
type NomInfo struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Rule      string `json:"rule"`
	Facts     int    `json:"facts"`
	Ships     int    `json:"ships,omitempty"` // facts sharing it places
	Distilled bool   `json:"distilled"`
	Redacted  bool   `json:"redacted,omitempty"` // ships its span redacted
	Target    string `json:"target,omitempty"`   // pre-aimed by the rule
	// Narrated says why a narrated nomination is narrated rather than
	// shared as its span or a redaction of it ("" when it isn't).
	Narrated string `json:"narrated,omitempty"`
	// reminted is set by a merge that minted the item again (not by one
	// the item already covered), so the scan checks it again.
	reminted bool
}

// AutoShare reports one nomination a share rule shared.
type AutoShare struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Target  string   `json:"target"`
	Rule    string   `json:"rule"`
	FactIDs []string `json:"fact_ids"`
	// Narrated says why, for a narration (see NomInfo.Narrated).
	Narrated string `json:"narrated,omitempty"`
}

// Why a nomination ships narrated.
const (
	narratedByEvaluator = "the evaluator chose narration"
	narratedCopyTooThin = "this target's share of the moment kept too little to redact"
	narratedByCheck     = "the share check flagged what would ship"
)

// Empty reports whether the scan changed nothing.
func (r ScanResult) Empty() bool {
	return len(r.Nominations) == 0 && len(r.Updated) == 0 &&
		len(r.AutoShared) == 0 && len(r.Blocked) == 0
}

// Scan runs one pass. since zero = since the last scan (or 24h on
// first run).
func Scan(root, dbPath string, l llm.LLM, since time.Time, project, actorUser, actorAgent string) (ScanResult, error) {
	return ScanWith(sharing.Publisher{Root: root, DBPath: dbPath, ActorUser: actorUser, ActorAgent: actorAgent}, l, since, project)
}

// ScanWith is Scan for the workspace pub names: its root, store and
// actor, and, on the server, the Host its auto-shares go through.
func ScanWith(pub sharing.Publisher, l llm.LLM, since time.Time, project string) (ScanResult, error) {
	return scanWith(pub, l, since, project, -1)
}

// scanWith is ScanWith, or with seg >= 0, a window of that segment of the
// active replay (see ScanReplaySegment). A replay window moves only its
// segment's cursor: never the arrival cursor or the last-scan time,
// which belong to the scans of new facts.
func scanWith(pub sharing.Publisher, l llm.LLM, since time.Time, project string, seg int) (ScanResult, error) {
	root, dbPath, actorUser := pub.Root, pub.DBPath, pub.ActorUser
	var res ScanResult
	if SharingDisabled() {
		return res, ErrSharingDisabled
	}
	// One scan at a time per root: two sessions ending together (the
	// parallel-worktree workflow) would otherwise double-spend LLM
	// calls and race the staging. The loser returns empty, not an error —
	// the winner's scan covers the same window.
	var release func()
	if seg >= 0 {
		release = trySegmentLock(root, seg)
	} else {
		release = tryScanLock(root)
	}
	if release == nil {
		return res, nil
	}
	defer release()
	if err := EnsureRulesFile(root); err != nil {
		return res, err
	}
	// Each scan reads targets' readers afresh, so a grant change
	// reaches the next scan's checks.
	forgetReaders(root)
	cfg, err := LoadRulesConfigFor(pub)
	if err != nil {
		return res, err
	}
	if seg < 0 {
		// Under the scan lock, which the reads pass takes too.
		res.Warnings = append(res.Warnings, rewritePending(pub, l, cfg)...)
	}
	// The user's rules are the whole standard: shmem adds none of its own
	// (the starter file EnsureRulesFile writes is where defaults live). A
	// file with no rules nominates nothing, so skip the evaluation.
	for _, p := range cfg.InertShareProjects() {
		res.Warnings = appendUnique(res.Warnings, fmt.Sprintf(
			"project %q is set to mode: share, but every rule that applies to it sets its own mode, so nothing auto-shares under the project setting; add a rule without a mode, or fix it with: shmem share rules --edit", p))
	}
	rules := cfg.aimedRulesFor(project)
	if len(rules) == 0 {
		// Nothing to evaluate against: move past what has arrived, so
		// rules added later start from then.
		if seg < 0 {
			skipArrived(root, dbPath)
		}
		return res, nil
	}
	// Lazy: the remote's shared-project listing is fetched only if some
	// nomination actually aims at a foreign target, once per scan.
	resolver := newTargetResolver()
	if pub.Host != nil {
		resolver = pub.TargetResolver()
	}
	// Items and shares recorded with the account as their target's
	// owner are the bare project's, for every dedup step below.
	ownItems := func(items []Item) []Item {
		for i := range items {
			items[i].Target = pub.OwnTarget(items[i].Target)
			if items[i].TargetOverride != "" {
				items[i].TargetOverride = pub.OwnTarget(items[i].TargetOverride)
			}
		}
		return items
	}

	// The window: by arrival since the last scan, by fact time since
	// an explicit moment, or a replay segment's next.
	var facts []types.Fact
	var next refreshState
	var replay *ReplayState
	var through time.Time
	var read int
	byArrival := since.IsZero() && seg < 0
	switch {
	case seg >= 0:
		replay = Replay(root)
		if replay == nil || seg >= len(replay.Segments) {
			return res, nil
		}
		if replay.Segments[seg].Done {
			res.Replay = replay
			return res, nil
		}
		var done bool
		facts, through, read, done, err = segmentWindow(replay.Segments[seg], dbPath, scanWindow, project, actorUser)
		if err == nil && done {
			res.Replay, res.replayErr = advanceSegment(root, *replay, seg, through, 0, true)
			return res, nil
		}
	case byArrival:
		facts, next, err = gatherWindow(root, dbPath, scanWindow, project, actorUser)
	default:
		facts, err = GatherFacts(dbPath, since, scanWindow, project, actorUser)
		if err == nil {
			facts = facts[:evaluatorFit(facts)]
		}
	}
	if err == nil {
		err = homeProjects(dbPath, facts, cfg)
	}
	if err != nil {
		return res, err
	}
	res.More = next.Backlog
	advance := func() {
		if seg >= 0 {
			// A replay asked for while this window ran replaced the one it
			// belongs to: the new one is left as it is.
			res.Replay, res.replayErr = advanceSegment(root, *replay, seg, through, read, false)
			return
		}
		if byArrival {
			saveScanState(root, next)
			return
		}
		// Advance to the newest fact actually evaluated, NOT wall-clock
		// now: the LLM calls take real time, and a fact written during
		// them is newer than everything gathered but older than now —
		// anchoring on now() would step past those and skip them. The
		// next scan re-examines from this fact's second onward (deduped
		// by span hash / coverage).
		SetLastEval(root, maxTimestamp(facts))
	}
	res.Evaluated = len(facts)
	if len(facts) == 0 {
		if byArrival || seg >= 0 {
			advance() // a replay window of only others' facts still moves its cursor
		} else {
			SetLastEval(root, time.Now())
		}
		return res, nil
	}

	ib, err := Open(root)
	if err != nil {
		return res, err
	}
	defer ib.Close()

	activeShares, sharedSources := sharedState(root, dbPath, pub.OwnTarget)
	coverSettled(sharedSources, ownItems(settledItems(ib)))
	pending, _ := ib.List(StatusStaged)
	pending = ownItems(pending)
	coverage := coverageTitles(pending, activeShares)

	noms, err := Evaluate(l, facts, rules, evaluatorNever(cfg, rules), coverage)
	if errors.Is(err, ErrUnreadable) {
		// Every later scan would read this same window and fail the
		// same way, so nothing after it would ever be nominated: move
		// past it, and say so where status shows it. Only a few in a
		// row, though: a model that never answers readably would skip
		// the whole backlog, so after that the scan fails and the facts
		// wait for a model that works.
		run := loadScanState(root).UnreadableRun
		if run >= maxUnreadableRun {
			return res, fmt.Errorf("%w; %d windows in a row were skipped, so scans stop here until the scan model answers in the expected format", err, run)
		}
		advance()
		if seg < 0 {
			recordUnreadable(root, len(facts), run+1)
		}
		res.Warnings = append(res.Warnings, fmt.Sprintf(
			"skipped %d facts: the scan model's answer for them could not be read, even on retry", len(facts)))
		return res, nil
	}
	if err != nil {
		return res, err
	}

	// A nomination under a name that is no rule's is kept, under no
	// rule: staged unaimed for review below, with a note saying so.
	// Then the answer is held to the prompt's limit, counted in
	// moments, those under a real rule first, so a name that isn't a
	// rule doesn't take a real moment's place.
	noms = capMoments(ruleless(noms, rules), maxMoments)

	discarded := discardedSpans(ib)
	noms = oneMomentPerRequest(noms, facts, discarded)
	noms = startAtAsk(noms, facts, claimedFacts(ib, sharedSources), requestAllowed(pub, l, cfg))

	settled := ownItems(settledItems(ib))
	siblings := newSiblingGroups(cfg, noms)
	for _, nom := range noms {
		span, evaluated := spanHash(nom.SourceIDs), nom.SourceIDs
		// What ships keeps each tool call's output only when the
		// nomination's rule says so; every mint, check, and share below
		// goes through this pub.
		pub := pub
		pub.CollapseTools, pub.ScrubPaths = cfg.CollapseTools(nom.Rule, nom.Project), true
		if anyOverlap(nom.SourceIDs, discarded) {
			continue // the user already said no to this span
		}

		// The matched rule's mode decides what happens; its target
		// (share or draft) pre-aims the nomination. Resolved first:
		// every dedup step below is per target.
		mode, target := cfg.ModeFor(nom.Rule, nom.Project)
		if nom.CrossProject {
			// A span crossing projects has no single project to route by;
			// never auto-share it under one project's rule — fall back to
			// a draft the user reviews and aims explicitly.
			mode, target = ModeDraft, ""
		}
		aimNote := ""
		if nom.unmatched {
			// No rule matched it, so none aims it or shares it without
			// review, a project's share default included. Said in the
			// scan result and on the item: a background scan's result
			// is never read.
			mode, target = ModeDraft, ""
			why := fmt.Sprintf("the scan model named rule %q for it, which isn't one of your rules", nom.named)
			if nom.named == "" {
				why = "the scan model named no rule for it"
			}
			aimNote = "no target: " + why + "; pick a target when you approve it"
			res.Warnings = appendUnique(res.Warnings, fmt.Sprintf("nominated %q unaimed for review: %s", nom.Title, why))
		}
		if replay != nil && !replay.AutoShare && mode == ModeShare {
			// A replay nominates only, unless asked to share (see
			// ReplayState): the rule's target still aims the draft.
			mode = ModeDraft
		}
		// A target the remote definitively doesn't know would make the
		// nomination dead on arrival (and a share-mode rule would
		// auto-share into a wall): stage it unaimed for review instead,
		// and say why — in the scan result AND on the item, since the
		// hook path never surfaces the result. Unverifiable (no remote,
		// remote unreachable) keeps the aim — the server stays the
		// authority.
		if target != "" {
			if chk := resolver.Check(target); chk.Status == sharing.TargetUnknown {
				res.Warnings = appendUnique(res.Warnings, fmt.Sprintf(
					"rule %q: target %q is unknown on the remote (%s) — nominating unaimed for review; fix the rule with: shmem share rules --edit",
					nom.Rule, target, chk.Hint()))
				aimNote = fmt.Sprintf("aim dropped: rule target %q is unknown on the remote (%s)", target, chk.Hint())
				mode, target = ModeDraft, ""
			}
		}

		if target == "" && aimNote == "" {
			aimNote = unaimedWhy(cfg, nom)
		}

		// Merge into an overlapping staged nomination for the same
		// target: span union, minted again over the union (see
		// mergeIntoPending). The pending slice is updated in place so a second
		// nomination overlapping the same item unions against the GROWN
		// span, not a stale snapshot.
		sibs := siblings.scope(cfg, span, target)
		merged, err := mergeIntoPending(ib, pub, l, dbPath, cfg, nom, target, sibs, siblings, sharedSources, pending)
		if err != nil {
			// A persist or re-distill failure on an overlapping item:
			// skip, don't fall through and create a duplicate nomination
			// for the same span (which would linger — Add's dedup keys on
			// the new item's own span hash, never the existing one's).
			continue
		}
		if merged != nil {
			// A merge mints the union again; a redacted one gets the same
			// check a fresh one does, whatever the new nomination's mode.
			for i := range pending {
				if pending[i].ID != merged.ID {
					continue
				}
				if checkTarget, ok := draftNeedsCheck(cfg, pending[i], pending[i].Aim(), facts); ok && merged.reminted {
					var held string
					pending[i], held, _ = recheck(ib, pub, l, dbPath, cfg, pending[i], nom, checkTarget)
					merged.Distilled, merged.Redacted, merged.Ships = pending[i].Narrated(), pending[i].Redacted(), len(pending[i].Shipping())
					if held != "" {
						ib.SetNote(pending[i].ID, draftHeld(held))
						res.Blocked = append(res.Blocked, pending[i].ID)
					}
				}
				break
			}
			res.Updated = append(res.Updated, *merged)
			continue
		}

		// A span partly shared to this target already: nominate only the
		// rest. Sharing refuses a fact the target already holds, and a
		// raw or redacted span ships each fact it leaves as it was under
		// its own id, so the shared part would block the whole span. A
		// narration ships new facts, so nothing refuses it, but narrating
		// what the target already holds tells its readers the same thing
		// twice: it narrates only the rest too.
		if target != "" {
			nom.SourceIDs = unshared(nom.SourceIDs, sharedSources[target])
		}

		// Everything already shared to this target, nothing new →
		// duplicate. (The coverage list catches most of these upstream;
		// this is the deterministic backstop.)
		if allIn(nom.SourceIDs, sharedSources[target]) || settledSpan(settled, nom.SourceIDs, target) || pendingSpan(pending, nom.SourceIDs, target) {
			continue
		}

		// Fresh moment.
		it := Item{ID: NewID(), Title: nom.Title, Summary: nom.Summary, Rule: nom.Rule,
			Project: nom.Project, SourceIDs: nom.SourceIDs, Target: target, Note: aimNote, Hide: nom.Redact, Siblings: sibs}

		// A moment nominated for several targets: this target gets the
		// parts its rule covers.
		why := "" // why it ships narrated, if it does
		if nom.Form == FormNarrate {
			why = narratedByEvaluator
		}
		if c, group, ok := siblings.copyFor(l, dbPath, cfg, span, target); ok && (c.omitted || c.neverHit) {
			// The copy is partitioned over the whole evaluated span; what
			// already reached this target is left out of what ships, in
			// either form.
			nom.SourceIDs = unshared(evaluated, sharedSources[target])
			it.SourceIDs = nom.SourceIDs
			if c.omitted {
				// Also tells a later redraft by the share check.
				nom.omit = siblingOmissions(cfg, nom.Rule, group)
			}
			switch {
			case nom.Form == FormNarrate || c.kept < minCopyChars:
				// The evaluator's narrate stands; the copy only adds what
				// to leave out.
				if nom.Form != FormNarrate {
					why = narratedCopyTooThin
				}
				nom.Form = FormNarrate
			default:
				cc := c.unshared(sharedSources[target])
				if m, merr := mintCopy(pub, l, nom, cfg, target, cc); merr == nil {
					nom.Form = FormRedact
					nom.SourceIDs = cc.ids()
					it.SourceIDs, it.ShipIDs, it.Form, it.Title = nom.SourceIDs, m.ShipIDs, m.Form, m.Title
				} else {
					nom.Form = FormNarrate
					why = "this target's share of the moment couldn't be redacted: " + merr.Error()
				}
			}
		}
		// Otherwise all of it is this target's: it ships as the
		// evaluator said, as if it had no siblings.

		// A span that would ship only bare tool calls (call lines, with
		// no text anyone wrote and no output kept) says nothing a reader
		// can use: it isn't nominated. A narration of it still can be.
		if nom.Form != FormNarrate && !it.Minted() && bareCalls(pub, dbPath, nom.SourceIDs) {
			continue
		}

		// A span too long to ship raw is trimmed instead.
		if nom.Form == FormRaw && spanChars(pub, dbPath, nom.SourceIDs) > maxRawChars {
			nom.Form = FormRedact
		}
		if nom.Form != FormRaw && !it.Minted() {
			mintTarget := target
			if mintTarget == "" {
				mintTarget = cfg.DefaultTarget()
			}
			m, derr := mintShareable(pub, l, dbPath, nom.SourceIDs, nom, cfg, mintTarget, nom.Form)
			if derr != nil {
				continue
			}
			nom.Form = m.Form
			it.ShipIDs, it.Form = m.ShipIDs, m.Form
			if m.Why != "" {
				why = m.Why
			}
			// A minted item is named for what ships: the narration's or
			// redaction's own title, not the scan's summary of the span,
			// which a separate model call wrote and which can say
			// something the shipped text doesn't.
			it.Title = m.Title
		}
		// So is a raw span that ships with tool output left out: the
		// scan's title may state what only that output showed.
		if nom.Form == FormRaw && !it.Minted() && leavesOut(pub, dbPath, nom.SourceIDs) {
			it.Title = shippedTitle(pub, l, dbPath, nom.SourceIDs, it.Title, it.Title)
		}
		it.NarratedWhy = narratedWhy(it, why)
		added, aerr := ib.Add(it)
		if aerr != nil || !added {
			continue
		}
		it.Status = StatusStaged
		pending = append(pending, it)

		// runCheck is the share check against checkTarget's never-rules
		// (see recheck); it points it, and its pending entry, at a redraft.
		runCheck := func(checkTarget string) (held string) {
			var redrafted bool
			it, held, redrafted = recheck(ib, pub, l, dbPath, cfg, it, nom, checkTarget)
			pending[len(pending)-1] = it
			if redrafted {
				why = narratedWhy(it, it.NarratedWhy)
			}
			return held
		}

		if mode != ModeShare || target == "" {
			// A draft isn't checked: the person reviews it. A redacted one
			// that ships the person's own request is, though. Nothing read
			// that request against the never-rules but the evaluator, and
			// a redaction that misses what it was told to hide (a name
			// replaced in a sentence it was told to cut) would show it in
			// the draft and ship it on approval.
			if checkTarget, ok := draftNeedsCheck(cfg, it, target, facts); ok {
				if held := runCheck(checkTarget); held != "" {
					ib.SetNote(it.ID, draftHeld(held))
					res.Blocked = append(res.Blocked, it.ID)
				}
			}
		}

		if mode == ModeShare && target != "" {
			if held := runCheck(target); held != "" {
				ib.SetNote(it.ID, held)
				res.Blocked = append(res.Blocked, it.ID)
				res.Nominations = append(res.Nominations, NomInfo{ID: it.ID, Title: it.Title, Rule: it.Rule,
					Facts: len(it.SourceIDs), Distilled: it.Narrated(), Redacted: it.Redacted(), Ships: len(it.Shipping()), Target: target, Narrated: narratedWhy(it, why)})
				continue
			}
			var status string
			res, status = autoShare(res, pub, ib, it, target)
			if status == StatusAutoShared {
				res.AutoShared[len(res.AutoShared)-1].Narrated = narratedWhy(it, why)
			}
			if status == StatusAutoShared {
				// Shared: no longer a merge candidate, and its span now
				// counts as shared to target for later nominations.
				pending[len(pending)-1].Status = status
				markShared(sharedSources, target, it.SourceIDs)
			}
			continue // auto-shared items report under shared:, not nominated:
		}
		res.Nominations = append(res.Nominations, NomInfo{ID: it.ID, Title: it.Title, Rule: it.Rule,
			Facts: len(it.SourceIDs), Distilled: it.Narrated(), Redacted: it.Redacted(), Ships: len(it.Shipping()), Target: target, Narrated: narratedWhy(it, why)})
	}

	advance()
	return res, nil
}

// mergedWhy is why a merge narrates it over the union, when the
// redaction didn't fail (that reason comes from mintShareable): the
// reason it was already narrated for, else the new nomination's
// evaluator choice, else fallback.
func mergedWhy(it Item, nomForm, fallback string) string {
	switch {
	case it.Narrated() && it.NarratedWhy != "":
		return it.NarratedWhy
	case nomForm == FormNarrate:
		return narratedByEvaluator
	}
	return fallback
}

// narratedWhy is why for a narrated item, "" for any other.
func narratedWhy(it Item, why string) string {
	if !it.Narrated() {
		return ""
	}
	return why
}

// newTargetResolver is swapped in tests; the default consults the
// configured remote's shared-project listing.
var newTargetResolver = sharing.NewTargetResolver

// appendUnique appends s unless already present: one rule aiming many
// nominations at the same bad target warns once.
func appendUnique(list []string, s string) []string {
	for _, have := range list {
		if have == s {
			return list
		}
	}
	return append(list, s)
}

// maxTimestamp returns the latest Timestamp among facts. The gather is
// ordered by second-granularity datetime(), so the last element is not
// reliably the newest at sub-second precision — scan them all.
func maxTimestamp(facts []types.Fact) time.Time {
	var max time.Time
	for _, f := range facts {
		if f.Timestamp.After(max) {
			max = f.Timestamp
		}
	}
	return max
}

// autoShare shares a fresh nomination per its share-mode rule. Never
// silent: the result carries every auto-share for the caller to
// announce, and a failure fails closed — the nomination stays pending
// with a visible note. Returns the item's resulting status.
func autoShare(res ScanResult, pub sharing.Publisher, ib *DB, it Item, target string) (ScanResult, string) {
	ids := it.Shipping()
	shareRes, err := pub.Share(ids, target)
	if err != nil {
		ib.SetNote(it.ID, "auto-share blocked: "+err.Error())
		res.Blocked = append(res.Blocked, it.ID)
		return res, StatusStaged
	}
	ib.SetStatus(it.ID, StatusAutoShared, it.DistilledID)
	if len(shareRes.FactIDs) > 0 {
		ib.SetPlaced(it.ID, shareRes.FactIDs[0])
	}
	logNominationShare(pub.Root, it, Placement{
		FactIDs: shareRes.FactIDs, Target: shareRes.Target,
		ActorUser: pub.ActorUser, ActorAgent: pub.ActorAgent,
	})
	ib.SetNote(it.ID, "rule: "+it.Rule)
	res.AutoShared = append(res.AutoShared, AutoShare{
		ID: it.ID, Title: it.Title, Target: shareRes.Target,
		Rule: it.Rule, FactIDs: ids,
	})
	return res, StatusAutoShared
}

// sharedState derives the active fact-share ledger entries and, per
// target, a map from SOURCE fact id → the shared fact covering it (the
// fact itself, or a shared distilled fact distilled from it). The ""
// key holds every target's sources: an unaimed nomination counts a share
// anywhere. The ledger drives this (shares minus unshares); live
// placement is the memberships relation, which `share show` reads.
func sharedState(root, dbPath string, own func(string) string) ([]shares.Entry, map[string]map[string]string) {
	var activeShares []shares.Entry
	sharedSources := map[string]map[string]string{}
	ledger, err := shares.Open(root)
	if err != nil {
		return activeShares, sharedSources
	}
	active, err := ledger.ActiveShares()
	ledger.Close()
	if err != nil {
		return activeShares, sharedSources
	}
	for _, e := range active {
		if e.Unit != shares.UnitFact {
			continue
		}
		e.Target = own(e.Target)
		activeShares = append(activeShares, e)
		markShared(sharedSources, e.Target, []string{e.Selector})
		// A redacted share placed a stand-in; its source is covered too.
		if src := e.Refs["redacted_source"]; src != "" {
			markShared(sharedSources, e.Target, []string{src})
		}
	}
	// Expand distilled provenance: a shared distilled fact covers its
	// sources in its target.
	if len(activeShares) > 0 {
		if memDB, derr := db.Open(dbPath, llm.NewMockLLM(), nil); derr == nil {
			for _, e := range activeShares {
				if f, gerr := memDB.Get(types.FactID(e.Selector)); gerr == nil && f != nil {
					for _, src := range strings.Split(f.Metadata["distilled_from"], ",") {
						if src = strings.TrimSpace(src); src != "" {
							sharedSources[e.Target][src] = e.Selector
							sharedSources[""][src] = e.Selector
						}
					}
				}
			}
			memDB.Close()
		}
	}
	return activeShares, sharedSources
}

// coverSettled counts each shared item's whole span as shared to its
// target while any of it still is. What ships can be less than the span
// (a record the share check flagged and left out, a fact redacted to
// nothing), and the ledger names only what shipped; without this, a
// later scan would nominate the left-out part to the same target again.
// An item whose share was taken back entirely covers nothing.
func coverSettled(sharedSources map[string]map[string]string, settled []Item) {
	for _, it := range settled {
		// It was shared where it was aimed, which a move can make
		// another target than its rule's.
		aim := it.Aim()
		if aim == "" {
			continue
		}
		for _, id := range it.SourceIDs {
			if _, ok := sharedSources[aim][id]; ok {
				markShared(sharedSources, aim, it.SourceIDs)
				break
			}
		}
	}
}

// markShared records ids as shared to target (and so to "", anywhere).
func markShared(sharedSources map[string]map[string]string, target string, ids []string) {
	for _, t := range []string{target, ""} {
		if sharedSources[t] == nil {
			sharedSources[t] = map[string]string{}
		}
		for _, id := range ids {
			sharedSources[t][id] = id
		}
	}
}

// mergeIntoPending folds a nomination into an overlapping pending one
// for the same target: span union; when either side is redacted or
// narrated, mint again over the union in the stricter of the two forms
// (see mergedForm), leaving out what both hide lists name, so a span
// that needed hiding never ships raw or less hidden because it merged
// into one that didn't. Only still-staged items merge —
// widening one a rule already auto-shared would claim facts that were
// never shared — and an unaimed side matches any target, so only a
// moment matching rules aimed at two targets stays two nominations.
// An item matches on where it is aimed (Item.Aim): one the user moved
// takes the moments for its new target, not its rule's. Returns the updated info (nil when nothing overlapped) and
// an error the caller MUST treat as "skip this nomination" — falling
// through to create a fresh one would duplicate the overlapping span,
// and (for a minted nomination) a persist or re-mint failure must
// leave the item consistent rather than half-updated. sibs is the new
// nomination's siblings (see Item.Siblings): with the item's own, the
// union is partitioned among them again, and the item ships its
// target's copy, as a fresh nomination with siblings would.
//
// sharedSources is what each target already holds (see sharedState):
// the union leaves out what the item's target does, in any form (a raw
// or redacted one ships each fact it leaves under its own id, and a
// narration would say it twice). parts remembers the scan's partitions.
//
// A nomination that falls inside the item adds no facts. It is minted
// again only when it brings a stricter form or a sibling the item
// didn't have. A hide list alone doesn't: the evaluator restates the
// same moment's hide list in new words on each scan that sees it, and
// re-minting for every rewording would spend model calls and churn the
// item's stand-ins for nothing new. Its entries join the item's hide
// list only when this merge mints the item again.
func mergeIntoPending(ib *DB, pub sharing.Publisher, l llm.LLM, dbPath string, cfg RulesConfig, nom Nomination, target string, sibs []Sibling, parts *siblingGroups, sharedSources map[string]map[string]string, pending []Item) (*NomInfo, error) {
	for idx := range pending {
		it := &pending[idx]
		aim := it.Aim()
		if it.Status != StatusStaged || (target != "" && aim != "" && aim != target) || !anyOverlap(nom.SourceIDs, toSet(it.SourceIDs)) {
			continue
		}
		// A nomination no rule matched stays apart from the aimed ones:
		// it joins only an unaimed item, and an aimed nomination never
		// folds into the item one made, where it would lose its rule,
		// its target and its auto-share.
		if (nom.unmatched && aim != "") || (target != "" && it.Rule == "" && it.Target == "") {
			continue
		}
		merged := unionIDs(it.SourceIDs, nom.SourceIDs)
		// The merged span ships under the pending item's rule.
		pub := pub
		pub.CollapseTools, pub.ScrubPaths = cfg.CollapseTools(it.Rule, it.Project), true
		chars := sync.OnceValue(func() int { return spanChars(pub, dbPath, merged) })
		form := mergedForm(*it, nom.Form, chars)
		newSibs := unionSiblings(aim, it.Siblings, sibs)
		if len(merged) == len(it.SourceIDs) && form == it.shipForm() && len(newSibs) == len(it.Siblings) && !it.NeedsRewrite() {
			// Fully contained, with nothing stricter to apply: nothing
			// new to persist. (A raw item that a redact or narrate
			// nomination falls inside is minted below, so it doesn't
			// ship raw.)
			return &NomInfo{ID: it.ID, Title: it.Title, Rule: it.Rule, Facts: len(merged), Distilled: it.Narrated(), Redacted: it.Redacted(), Ships: len(it.Shipping()), Target: aim}, nil
		}

		// Mint over the widened span BEFORE persisting anything: a
		// minted nomination whose span is committed while its mint fails
		// would report the full count but still ship the stale, narrower
		// fact. Mint first; commit the span and the new minted id
		// atomically only on success.
		next := *it
		next.SourceIDs = merged
		next.Hide = unionIDs(it.Hide, nom.Redact)
		next.Siblings = newSibs
		// Mint for where the item ships: a move (Item.Aim) can aim it
		// elsewhere than the rule's target it still merges on.
		mintTarget := it.Aim()
		if mintTarget == "" {
			mintTarget = cfg.DefaultTarget()
		}
		// The union ships in the stricter of the two forms, leaving out
		// what either side had to.
		named := nom
		named.Title, named.Redact, named.SourceIDs = it.Title, next.Hide, merged
		var shared map[string]string
		if t := cmp.Or(it.Aim(), target); t != "" {
			shared = sharedSources[t]
		}
		c, group, split := splitMerged(l, dbPath, cfg, parts, next)
		switch {
		case split:
			// Another target's parts are in the union: this target gets
			// its copy, or a narration that leaves their parts out.
			if c.omitted {
				named.omit = siblingOmissions(cfg, it.Rule, group)
			}
			var m minted
			copied := false
			fallback := narratedCopyTooThin
			if form != FormNarrate && c.kept >= minCopyChars {
				cc := c.unshared(shared)
				cm, cerr := mintCopy(pub, l, named, cfg, mintTarget, cc)
				if cerr == nil {
					m, copied = cm, true
					next.SourceIDs = cc.ids()
				} else {
					fallback = "this target's share of the moment couldn't be redacted: " + cerr.Error()
				}
			}
			why := ""
			if !copied {
				var derr error
				// Like any narration, it leaves out what the target
				// already holds (see Scan).
				next.SourceIDs = unshared(merged, shared)
				named.SourceIDs = next.SourceIDs
				if m, derr = mintShareable(pub, l, dbPath, next.SourceIDs, named, cfg, mintTarget, FormNarrate); derr != nil {
					return nil, derr
				}
				why = mergedWhy(*it, nom.Form, fallback)
			}
			next.DistilledID, next.ShipIDs, next.Form, next.Title = "", m.ShipIDs, m.Form, m.Title
			next.NarratedWhy = why
		case form == FormRaw:
			next.SourceIDs = unshared(merged, shared)
			// The wider span is named for what it ships (see Scan).
			if leavesOut(pub, dbPath, next.SourceIDs) {
				next.Title = shippedTitle(pub, l, dbPath, next.SourceIDs, it.Title, it.Title)
			}
		default:
			// Redacted or narrated, the union leaves out what the
			// target already holds.
			next.SourceIDs = unshared(merged, shared)
			named.SourceIDs = next.SourceIDs
			m, derr := mintShareable(pub, l, dbPath, named.SourceIDs, named, cfg, mintTarget, form)
			if derr != nil {
				// Leave the item untouched and skip; a later scan retries.
				return nil, derr
			}
			next.DistilledID, next.ShipIDs, next.Form, next.Title = "", m.ShipIDs, m.Form, m.Title
			next.NarratedWhy = cmp.Or(m.Why, mergedWhy(*it, nom.Form, ""))
		}
		if form == FormRaw && !split {
			next.NarratedWhy = ""
		}

		if err := ib.UpdateSpanDistilled(next); err != nil {
			return nil, err
		}
		// What the item shipped before is replaced: drop its old
		// stand-ins (a fact the new span ships as itself is never one).
		if gone := without(standIns(*it), next.ShipIDs); len(gone) > 0 {
			_, _ = pub.Delete(gone)
		}
		if next.Note == rewriteNote {
			// It ships again: the note saying it can't is stale.
			_ = ib.SetNote(next.ID, "")
			next.Note = ""
		}
		*it = next // keep the caller's snapshot current
		return &NomInfo{ID: it.ID, Title: it.Title, Rule: it.Rule, Facts: len(merged), Distilled: it.Narrated(), Redacted: it.Redacted(), Ships: len(it.Shipping()), Target: aim, reminted: true}, nil
	}
	return nil, nil
}

// splitMerged partitions a merged item's span among its target and its
// siblings' (see partitionSiblings) and returns its target's copy and
// the group. split is false when the item has no siblings, the
// partition failed, or all of the span is its target's: it then ships
// as if it had none. Its target is where it is aimed (Item.Aim), so a
// moved item takes the part for the target it ships to.
func splitMerged(l llm.LLM, dbPath string, cfg RulesConfig, parts *siblingGroups, it Item) (c targetCopy, group []Nomination, split bool) {
	aim := it.Aim()
	if aim == "" || len(it.Siblings) == 0 {
		return c, nil, false
	}
	group = []Nomination{{Rule: it.Rule, Project: it.Project, SourceIDs: it.SourceIDs}}
	targets := []string{aim}
	for _, s := range it.Siblings {
		if s.Target == aim {
			continue
		}
		group = append(group, Nomination{Rule: s.Rule, Project: it.Project, SourceIDs: it.SourceIDs})
		targets = append(targets, s.Target)
	}
	if len(targets) == 1 {
		return c, nil, false
	}
	copies, ok := parts.partition(l, dbPath, cfg, group, targets)
	if !ok {
		return c, nil, false
	}
	c = copies[aim]
	return c, group, c.omitted || c.neverHit
}

// unionSiblings is a's siblings and b's, each target once, leaving out
// own.
func unionSiblings(own string, a, b []Sibling) []Sibling {
	seen := map[string]bool{own: true}
	var out []Sibling
	for _, s := range append(append([]Sibling{}, a...), b...) {
		if s.Target == "" || seen[s.Target] {
			continue
		}
		seen[s.Target] = true
		out = append(out, s)
	}
	return out
}

// mergedForm is the form a pending item it ships in once a nomination
// of form merges into it: the stricter of the two (raw, then redact,
// then narrate), so neither side ships in a form that keeps more than
// it allowed. A raw union over the raw cap (chars, asked only then) is
// trimmed by a redaction.
func mergedForm(it Item, form string, chars func() int) string {
	switch own := it.shipForm(); {
	case own == FormNarrate || form == FormNarrate:
		return FormNarrate
	case own == FormRedact || form == FormRedact || chars() > maxRawChars:
		return FormRedact
	}
	return FormRaw
}

// minted is what mintShareable made for a nomination to ship: a
// redacted or narrated span.
type minted struct {
	ShipIDs []string
	Title   string
	Form    string
	// Why is set when a redaction asked for was narrated instead.
	Why string
}

// mintShareable mints what a redact or narrate nomination ships, as a
// span either way, so readers keep who said what and when. FormRedact
// redacts the span record by record: each fact ships as itself, or as a
// stand-in with its redacted text. A narration ships one fact per step,
// each in the place of the record it reports and marked narrated (see
// mintNarration). A redaction falls back to a narration when it can't
// be verified or, for a span over maxRawChars, can't trim it under the
// cap. The never-criteria protecting the TARGET project (global +
// target-scoped) ride into both as what must be left out.
func mintShareable(pub sharing.Publisher, l llm.LLM, dbPath string, ids []string, nom Nomination, cfg RulesConfig, target, form string) (minted, error) {
	facts, err := loadFacts(dbPath, ids)
	if err != nil {
		return minted{}, err
	}
	if len(facts) == 0 {
		return minted{}, fmt.Errorf("no facts resolved")
	}
	sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	omissions := append(neverOmissions(cfg, target), nom.omit...)

	why := ""
	if form == FormRedact {
		// Redacted from the text as collapsed, paths and all: the share
		// filters read the stand-ins before the paths are scrubbed.
		records := make([]string, len(facts))
		for i, f := range facts {
			records[i] = pub.Unscrubbed().ShipContent(f)
		}
		hide := append(append([]string{}, nom.Redact...), omissions...)
		ship, title, rerr := redactSpan(pub, l, facts, records, records, nil, hide, hide, nom.Summary, ids)
		if rerr == nil {
			// Named for what the redaction left: its own headline, or
			// one asked for when its answer gave none.
			if title == "" {
				title = shippedTitle(pub, l, dbPath, ship, nom.Title, nom.Title)
			}
			return minted{ShipIDs: ship, Title: title, Form: FormRedact}, nil
		}
		why = "the redaction failed: " + rerr.Error()
	}

	title, lines, err := distill.DistillLines(l, facts, nom.Summary, append(omissions, nom.Redact...))
	if err != nil {
		return minted{}, err
	}
	ship, err := mintNarration(pub, facts, title, lines, ids)
	if err != nil {
		return minted{}, err
	}
	return minted{ShipIDs: ship, Title: title, Form: FormNarrate, Why: why}, nil
}

// mintNarration ships a narration as a span: each line a fact in the
// place of the record it reports (facts, in order, are what it was
// drafted from), under the line's speaker, at the record's time,
// nudged forward where needed so the lines keep their order, marked
// narrated (see Publisher.MintNarrated). The first line leads with the
// narration's title as "# <title>" (see sharing.WithHeadline): it is the
// headline a reader in any account sees for the whole record. The title
// is also kept in narration_title, which stays with the author. On a
// failure the lines already minted are deleted.
func mintNarration(pub sharing.Publisher, facts []types.Fact, title string, lines []distill.Line, span []string) ([]string, error) {
	var ship []string
	var prev time.Time
	for i, ln := range lines {
		var extra map[string]string
		text := ln.Text
		if i == 0 && title != "" {
			extra = map[string]string{"narration_title": title}
			text = sharing.WithHeadline(title, text)
		}
		src := facts[ln.Record]
		at := src.Timestamp
		if !prev.IsZero() && !at.After(prev) {
			at = prev.Add(time.Millisecond)
		}
		prev = at
		id, err := pub.MintNarrated(src, ln.Speaker, text, at, span, extra)
		if err != nil {
			if len(ship) > 0 {
				_, _ = pub.Delete(ship)
			}
			return nil, err
		}
		ship = append(ship, string(id))
	}
	return ship, nil
}

// withoutHeadline is a narration's lines with the headline the first
// one leads with taken off, for reading them under the title: the check
// judges the headline once, as the title, not again as record 0.
func withoutHeadline(lines []types.Fact) []types.Fact {
	if len(lines) == 0 {
		return lines
	}
	if _, body, ok := sharing.NarrationHeadline(lines[0]); ok {
		lines = slices.Clone(lines)
		lines[0].Content = body
	}
	return lines
}

// narrationText is a narrated span's lines as one text, for the share
// check and the empty-draft test.
func narrationText(facts []types.Fact) string {
	lines := make([]string, len(facts))
	for i, f := range withoutHeadline(facts) {
		lines[i] = f.Content
	}
	return strings.Join(lines, "\n")
}

// redactSpan redacts a span record by record and mints what it ships:
// each fact the redaction left alone as itself, each one it changed as a
// stand-in with the redacted text, and each one whose redaction failed
// even on retry as narrated lines in its place (its speaker, its time),
// leaving out narrateHide. A fact the narration has nothing to say for
// ships as [omitted]. One fact going wrong no longer narrates the whole
// moment; that happens only when RedactRecords fails outright (too
// little of the span kept, the model declining, a garbled answer).
//
// sent is what each fact is given to the redaction as, orig what it
// ships as when left alone (the same, except for a per-target copy,
// whose records carry its omission marks); mark, if set, is applied to
// each redacted record before it's compared or minted.
//
// title is the redaction's own headline for what it left, "" when its
// answer gave none.
func redactSpan(pub sharing.Publisher, l llm.LLM, facts []types.Fact, sent, orig []string, mark func(string) string, hide, narrateHide []string, about string, span []string) (ship []string, title string, err error) {
	redacted, failed, title, err := distill.RedactRecords(l, sent, hide, maxRawChars)
	if err != nil {
		return nil, "", err
	}
	for i := range failed {
		if failed[i] != nil {
			redacted[i] = sent[i] // left as it was, for the guard
		}
	}
	if redacted, err = guardRecords(facts, sent, redacted); err != nil {
		return nil, "", err
	}
	var bad []types.Fact
	at := map[int]int{} // bad's index → facts'
	for i := range failed {
		if failed[i] != nil {
			at[len(bad)] = i
			bad = append(bad, facts[i])
		}
	}
	lines := map[int][]distill.Line{}
	if len(bad) > 0 {
		_, ls, derr := distill.DistillLines(l, bad, about, narrateHide)
		if derr != nil && !errors.Is(derr, distill.ErrNoSteps) {
			return nil, "", fmt.Errorf("narrating the facts the redaction couldn't keep: %w", derr)
		}
		// Nothing to say for them (all of it to be left out): each ships
		// as [omitted], below.
		for _, ln := range ls {
			i := at[ln.Record]
			ln.Record = 0
			lines[i] = append(lines[i], ln)
		}
	}
	var made []string
	undo := func(err error) ([]string, string, error) {
		if len(made) > 0 {
			_, _ = pub.Delete(made)
		}
		return nil, "", err
	}
	for i, f := range facts {
		text := redacted[i]
		if mark != nil {
			text = mark(text)
		}
		switch {
		case failed[i] != nil && len(lines[i]) > 0:
			ids, err := mintNarration(pub, []types.Fact{f}, "", lines[i], span)
			if err != nil {
				return undo(err)
			}
			ship, made = append(ship, ids...), append(made, ids...)
			continue
		case failed[i] != nil:
			text = distill.Omitted
		case strings.Join(strings.Fields(orig[i]), " ") == strings.Join(strings.Fields(text), " "):
			ship = append(ship, string(f.ID))
			continue
		}
		id, err := pub.MintStandIn(f, text)
		if err != nil {
			return undo(err)
		}
		ship, made = append(ship, string(id)), append(made, string(id))
	}
	return ship, title, nil
}

// leavesOut reports whether a span shipped raw by pub loses part of
// what its facts hold (see Publisher.LeavesOut): the evaluator titled
// more than ships. A span that can't be loaded doesn't.
func leavesOut(pub sharing.Publisher, dbPath string, ids []string) bool {
	facts, err := loadFacts(dbPath, ids)
	if err != nil {
		return false
	}
	return slices.ContainsFunc(facts, pub.LeavesOut)
}

// shippedTitle is a headline for what ship holds as pub ships it,
// written from that text alone (see distill.Title): keep, if set, is
// the headline it has, kept when the text supports it. When the model
// gives none, it is fallback: a nomination with a stale headline is
// still better reviewed than lost.
func shippedTitle(pub sharing.Publisher, l llm.LLM, dbPath string, ship []string, keep, fallback string) string {
	facts, err := loadFacts(dbPath, ship)
	if err != nil || len(facts) == 0 {
		return fallback
	}
	sort.SliceStable(facts, func(i, j int) bool { return facts[i].Timestamp.Before(facts[j].Timestamp) })
	title, err := distill.Title(l, distill.FormatFactsForDistill(shipView(pub, facts)), keep)
	if err != nil {
		return fallback
	}
	return title
}

// mintStandIns is what a redacted span ships: each fact whose record
// the redaction left as it was, as itself; each one it changed, as a
// new stand-in holding the redacted text. On a failure the stand-ins
// already minted are deleted.
func mintStandIns(pub sharing.Publisher, facts []types.Fact, records, redacted []string) ([]string, error) {
	ship := make([]string, len(facts))
	var made []string
	for i, f := range facts {
		if strings.Join(strings.Fields(records[i]), " ") == strings.Join(strings.Fields(redacted[i]), " ") {
			ship[i] = string(f.ID)
			continue
		}
		id, err := pub.MintStandIn(f, redacted[i])
		if err != nil {
			if len(made) > 0 {
				_, _ = pub.Delete(made)
			}
			return nil, err
		}
		ship[i] = string(id)
		made = append(made, string(id))
	}
	return ship, nil
}

// minKeptRecord is the length past which a person's or agent's record
// (a message, a report) may not vanish from a redaction trimmed to the
// raw cap: it must be shortened instead (see guardRecords).
const minKeptRecord = 1000

// guardRecords holds a redaction to what it may drop. sent is what each
// record was before it (just omittedMark for a record a per-target copy
// already left out), and redacted what came back. A tool call that came
// back as just [omitted] loses what shows what the agent did, so it
// keeps its call line, with its output left out, as long as the span
// still fits the raw cap. When something was named to hide, the call
// line itself may hold it: the share check reads every redacted span
// before it ships (an auto-share always; a draft too, see
// draftNeedsCheck), so a line that does is caught there, and the
// moment is redrafted or held. When the span was over
// the raw cap, a long message or report that came back as just
// [omitted] was dropped to fit rather than shortened, and the redaction
// is refused.
func guardRecords(facts []types.Fact, sent, redacted []string) ([]string, error) {
	total := 0
	for _, s := range sent {
		total += len(s)
	}
	trimmed := total > maxRawChars
	out := append([]string{}, redacted...)
	restored := false
	for i, f := range facts {
		if strings.TrimSpace(out[i]) != distill.Omitted || strings.TrimSpace(sent[i]) == omittedMark {
			continue
		}
		switch {
		case sharing.IsToolCall(f) && sentCall(f, sent[i]):
			// The call line only: text the call carried (a commit
			// message, a written document) may be why it was dropped.
			out[i] = callLine(sent[i])
			restored = true
		case trimmed && types.Speaker(f) != types.SourceTool && len(sent[i]) > minKeptRecord:
			return nil, fmt.Errorf("%w: a %d-character record was dropped to fit the raw cap", distill.ErrCannotRedact, len(sent[i]))
		}
	}
	if restored && trimmed {
		n := 0
		for _, o := range out {
			n += len(o)
		}
		if n > maxRawChars {
			return nil, fmt.Errorf("%w: the restored call lines put the span over the raw cap", distill.ErrCannotRedact)
		}
	}
	return out, nil
}

// callLine is a tool call as collapsed, cut to its call line and the
// mark that something followed it.
func callLine(s string) string {
	c := sharing.CollapseTool(s)
	line, rest, _ := strings.Cut(c, "\n")
	if strings.TrimSpace(rest) == "" {
		return line
	}
	return line + "\n" + sharing.ToolOutputOmitted
}

// sentCall reports whether sent, the record a redaction was given for
// the tool call f, opens with f's call line: as stored, or as
// collapsing clips it.
func sentCall(f types.Fact, sent string) bool {
	first := func(s string) string {
		line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
		return strings.TrimSpace(line)
	}
	line := first(sent)
	return line == first(f.Content) || line == first(sharing.CollapseTool(f.Content))
}

// standIns is the stand-ins among a redacted item's ship ids: the ones
// that aren't its own span facts.
func standIns(it Item) []string {
	src := toSet(it.SourceIDs)
	var out []string
	for _, id := range it.ShipIDs {
		if !src[id] {
			out = append(out, id)
		}
	}
	return out
}

// unaimedNotePrefix begins every note unaimedWhy writes. A listed item
// with a chosen target drops such a note (see List).
const unaimedNotePrefix = "no target: "

// unaimedWhy says why nom has no target, for the item's note: review
// shows an unaimed draft with nothing to say where it would go, and the
// person approving it needs to know whether that's the rule or the
// moment.
func unaimedWhy(cfg RulesConfig, nom Nomination) string {
	// Every reason starts with unaimedNotePrefix, which listing reads.
	const pick = "; pick a target when you approve it"
	if nom.CrossProject {
		return "no target: the moment spans more than one project, so no one project's rule aims it" + pick
	}
	for _, r := range cfg.routingRules(nom.Project) {
		if r.Title == nom.Rule {
			return fmt.Sprintf("no target: rule %q names none%s, or give the rule one with: shmem share rules --edit", nom.Rule, pick)
		}
	}
	if projects.IsDefault(nom.Project) {
		return fmt.Sprintf("no target: the moment's facts have no project, so only global rules and the %q project's rules aim it, and %q isn't one%s", projects.DefaultProject, nom.Rule, pick)
	}
	return fmt.Sprintf("no target: rule %q isn't one of project %q's rules or a global one, so nothing aims it%s", nom.Rule, nom.Project, pick)
}

// evaluatorNever is the never rules the evaluator judges forms by: the
// global ones, then each aimed target's own, marked with the target.
func evaluatorNever(cfg RulesConfig, rules []Rule) []Rule {
	out := append([]Rule{}, cfg.Never...)
	seen := map[string]bool{}
	for _, r := range rules {
		// A rule with no target mints for the default target (see
		// mintTarget), so its moments are judged against that target's
		// never-rules too.
		target := r.Target
		if target == "" {
			target = cfg.DefaultTarget()
		}
		if seen[target] {
			continue
		}
		seen[target] = true
		for _, n := range expandedNever(cfg, target)[len(cfg.Never):] {
			n.Target = target
			out = append(out, n)
		}
	}
	return out
}

// bareCalls reports whether every fact in the span is a tool call that
// would ship as its call line alone (see sharing.Bare). A span that
// can't be loaded isn't.
func bareCalls(pub sharing.Publisher, dbPath string, ids []string) bool {
	facts, err := loadFacts(dbPath, ids)
	if err != nil || len(facts) == 0 {
		return false
	}
	for _, f := range facts {
		if !sharing.IsToolCall(f) || !sharing.Bare(pub.ShipContent(f)) {
			return false
		}
	}
	return true
}

// spanChars is the length of a span's text as it would ship raw, with
// tool output left out when pub collapses it. A span that can't be
// loaded counts as empty: the share itself fails on it later, loudly.
func spanChars(pub sharing.Publisher, dbPath string, ids []string) int {
	facts, err := loadFacts(dbPath, ids)
	if err != nil {
		return 0
	}
	n := 0
	for _, f := range facts {
		n += len(pub.ShipContent(f))
	}
	return n
}

func allIn(ids []string, sharedSources map[string]string) bool {
	for _, id := range ids {
		if _, ok := sharedSources[id]; !ok {
			return false
		}
	}
	return len(ids) > 0
}

// unshared is ids without those already shared to a target (shared, a
// target's entry in sharedSources), in order; all of ids when every one
// is.
func unshared(ids []string, shared map[string]string) []string {
	if rest := notIn(ids, shared); len(rest) > 0 {
		return rest
	}
	return ids
}

// notIn returns the ids not in sharedSources, in order.
func notIn(ids []string, sharedSources map[string]string) []string {
	var out []string
	for _, id := range ids {
		if _, ok := sharedSources[id]; !ok {
			out = append(out, id)
		}
	}
	return out
}

// settledItems lists nominations already shared (manually or by rule).
func settledItems(ib *DB) []Item {
	var out []Item
	for _, status := range []string{StatusShared, StatusAutoShared} {
		items, _ := ib.List(status)
		out = append(out, items...)
	}
	return out
}

// settledSpan reports whether exactly this span was already shared as a
// nomination for target. The ledger can miss it — a share edited by
// hand ships a fact with no provenance — so this is the backstop. A
// manually shared unaimed nomination keeps no target, so it counts for
// every target. A nomination counts for where it was aimed (Item.Aim).
func settledSpan(settled []Item, ids []string, target string) bool {
	h := spanHash(ids)
	for _, it := range settled {
		aim := it.Aim()
		if (aim == "" || target == "" || aim == target) && spanHash(it.SourceIDs) == h {
			return true
		}
	}
	return false
}

// pendingSpan reports whether exactly this span already awaits review
// aimed at target. Add dedups on the rule's target, so a nomination the
// user moved to target would otherwise be nominated there a second
// time; mergeIntoPending catches most of these, this is the backstop.
func pendingSpan(pending []Item, ids []string, target string) bool {
	if target == "" {
		return false
	}
	h := spanHash(ids)
	for _, it := range pending {
		if it.Status == StatusStaged && it.Aim() == target && spanHash(it.SourceIDs) == h {
			return true
		}
	}
	return false
}

func discardedSpans(ib *DB) map[string]bool {
	spans := map[string]bool{}
	items, err := ib.List(StatusDiscarded)
	if err != nil {
		return spans
	}
	for _, it := range items {
		for _, id := range it.SourceIDs {
			spans[id] = true
		}
	}
	return spans
}

// coverage caps: this list rides into the evaluator prompt on every
// (on-by-default) scan, so neither half may grow without bound. Pending
// nominations accumulate until the user shares or discards them, so an
// inattentive backlog would otherwise inflate the per-scan prompt (cost,
// and eventually a context-limit failure) indefinitely.
const (
	maxCoverage        = 40 // total "already captured" hints in the prompt
	maxCoveragePending = 20 // ... of which at most this many pending noms
)

// coverageTitles lists what the evaluator should treat as already
// captured: the most-recent pending nomination headlines and shared
// snippets, each capped (pending is newest-first) and labeled with its
// target, since a moment captured for one target may still be due to
// another.
func coverageTitles(pending []Item, activeShares []shares.Entry) []string {
	var out []string
	for _, it := range pending {
		if len(out) >= maxCoveragePending {
			break
		}
		if aim := it.Aim(); aim != "" {
			out = append(out, it.Title+" (nominated for "+aim+")")
		} else {
			out = append(out, it.Title+" (nominated)")
		}
	}
	for _, e := range activeShares {
		if len(out) >= maxCoverage {
			break
		}
		if s := e.Refs["snippet"]; s != "" {
			out = append(out, s+" (shared to "+e.Target+")")
		}
	}
	return out
}

func toSet(ids []string) map[string]bool {
	s := make(map[string]bool, len(ids))
	for _, id := range ids {
		s[id] = true
	}
	return s
}

func anyOverlap(ids []string, set map[string]bool) bool {
	for _, id := range ids {
		if set[id] {
			return true
		}
	}
	return false
}

func unionIDs(a, b []string) []string {
	seen := toSet(a)
	out := append([]string{}, a...)
	for _, id := range b {
		if !seen[id] {
			out = append(out, id)
			seen[id] = true
		}
	}
	return out
}

// recheck runs the share check on it against target's never-rules and
// points it at the redraft when the check made one (redrafted: as a
// narration where it wasn't). held is why a draft still flagged is held,
// "" when it passed.
func recheck(ib *DB, pub sharing.Publisher, l llm.LLM, dbPath string, cfg RulesConfig, it Item, nom Nomination, target string) (out Item, held string, redrafted bool) {
	checked, rejected, held := checkAutoShare(pub, l, dbPath, cfg, it, nom, target)
	redrafted = checked.Narrated() && !it.Narrated()
	if slices.Equal(checked.Shipping(), it.Shipping()) {
		return it, held, false
	}
	// Point the item at the redraft before dropping the rejected draft;
	// if that fails, drop the redraft and keep what the item points at.
	if err := ib.UpdateSpanDistilled(checked); err != nil {
		if made := without(standIns(checked), it.Shipping()); len(made) > 0 {
			_, _ = pub.Delete(made)
		}
		return it, "auto-share held: " + err.Error(), false
	}
	if len(rejected) > 0 {
		_, _ = pub.Delete(rejected)
	}
	return checked, held, redrafted
}

// draftNeedsCheck reports whether a draft gets the share check, and the
// target to check it for. A raw or narrated draft isn't checked: the
// person reviews it. A redacted one is, though: a redaction that misses
// what it was told to hide (a name replaced in a sentence it was told to
// cut), or a tool call's line restored after the redaction dropped it
// (see guardRecords), would show in the draft and ship on approval. It
// is checked for the target it was minted for (the default target when
// it has none), and only when that target has never-rules or the item
// names something to hide.
func draftNeedsCheck(cfg RulesConfig, it Item, target string, facts []types.Fact) (string, bool) {
	if len(it.ShipIDs) == 0 || it.Narrated() {
		return "", false
	}
	if target == "" {
		target = cfg.DefaultTarget()
	}
	if len(expandedNever(cfg, target)) == 0 && len(it.Hide) == 0 {
		return "", false
	}
	return target, true
}

// draftHeld words a held share check's note for a draft.
func draftHeld(held string) string {
	return strings.Replace(held, "auto-share held", "draft held", 1)
}

// rewritePending writes again the text of each nomination awaiting
// review that has none (Item.NeedsRewrite: FixReadNominations deleted
// what was written from the reads it held), from its span. It is minted
// as a merge mints a pending item's union (mergeIntoPending), here of
// the item with itself: in its form, under its rule's tool-output
// setting, as its target's copy when it has siblings, leaving out what
// its hide list names and what its target already holds; then a
// redaction gets the draft check a merged one does. It stays in
// review. One that fails is left to the next scan, with a warning.
func rewritePending(pub sharing.Publisher, l llm.LLM, cfg RulesConfig) []string {
	ib, err := Open(pub.Root)
	if err != nil {
		return []string{"rewriting nominations: " + err.Error()}
	}
	defer ib.Close()
	items, err := ib.List(StatusStaged)
	if err != nil {
		return []string{"rewriting nominations: " + err.Error()}
	}
	if !slices.ContainsFunc(items, Item.NeedsRewrite) {
		return nil
	}
	for i := range items {
		items[i].Target = pub.OwnTarget(items[i].Target)
		if items[i].TargetOverride != "" {
			items[i].TargetOverride = pub.OwnTarget(items[i].TargetOverride)
		}
	}
	_, sharedSources := sharedState(pub.Root, pub.DBPath, pub.OwnTarget)
	parts := newSiblingGroups(cfg, nil)
	var warnings []string
	for i := range items {
		if !items[i].NeedsRewrite() {
			continue
		}
		it := items[i]
		nom := Nomination{Title: it.Title, Summary: it.Summary, Rule: it.Rule, Project: it.Project,
			SourceIDs: it.SourceIDs, Form: it.Form, Redact: it.Hide}
		info, err := mergeIntoPending(ib, pub, l, pub.DBPath, cfg, nom, "", nil, parts, sharedSources, items[i:i+1])
		if err == nil && (info == nil || items[i].NeedsRewrite()) {
			err = errors.New("nothing was written")
		}
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("nomination %s is still to be rewritten without reads: %v", it.ID, err))
			continue
		}
		it = items[i]
		if checkTarget, ok := draftNeedsCheck(cfg, it, it.Aim(), nil); ok {
			cpub := pub
			cpub.CollapseTools, cpub.ScrubPaths = cfg.CollapseTools(it.Rule, it.Project), true
			if _, held, _ := recheck(ib, cpub, l, pub.DBPath, cfg, it, nom, checkTarget); held != "" {
				_ = ib.SetNote(it.ID, draftHeld(held))
			}
		}
	}
	return warnings
}
