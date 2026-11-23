package staging

import (
	"slices"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The evaluator picks the facts that make a moment, and it usually
// starts at the agent's first step, after the request that set the work
// going. A reader then sees what was done but not what was asked. So a
// nominated span is extended back to that request: the nearest earlier
// user message from the same session, when the window holds it.
//
// Only a fresh moment is extended, and only with a request nothing else
// has a claim on. A span any of whose facts is already part of a
// nomination (pending, shared or discarded) or a share is left as the
// evaluator chose it, so the scan's duplicate checks still recognize
// it. A request that is part of another nomination or share is left
// where it is: adding it would merge two moments, ship a fact twice, or
// reopen something the user discarded. A nomination that can't be
// extended goes ahead as the evaluator chose it.
//
// The request is a message the person typed. A note an agent wrote
// with add_memory is stored as the user's too, but marked (capture), and
// is passed over.
//
// The evaluator judged the moment's facts against the never-rules, but
// not a request it left out, so a request is added only when allow says
// it may ship (see requestAllowed). A moment aimed at several targets
// takes the request only when every one of its nominations allows it,
// so they stay alike.

// startAtAsk extends each nomination in noms (resolved against facts,
// the window in order) back to the user message that began it. claimed
// holds fact ids other nominations or shares already account for.
// Nominations of the same moment (the same span, aimed at different
// targets) are extended alike. allow, when not nil, decides whether a
// request may join a nomination.
func startAtAsk(noms []Nomination, facts []types.Fact, claimed map[string]bool, allow func(ask types.Fact, n Nomination) bool) []Nomination {
	// The span each nomination had as the evaluator chose it, before any
	// is extended: what groups a moment's nominations together.
	spans := make([]string, len(noms))
	for i, n := range noms {
		spans[i] = spanHash(n.SourceIDs)
	}
	allowed := map[string]bool{} // span -> every nomination of it allows its request
	mayAdd := func(span string, ask types.Fact) bool {
		if allow == nil {
			return true
		}
		ok, seen := allowed[span]
		if !seen {
			ok = true
			for j, m := range noms {
				if spans[j] == span && !allow(ask, m) {
					ok = false
					break
				}
			}
			allowed[span] = ok
		}
		return ok
	}
	pos := make(map[string]int, len(facts))
	for i, f := range facts {
		pos[string(f.ID)] = i
	}
	// takenBy is the span each fact belongs to in this scan: the spans
	// the evaluator chose, then the asks added to them. A fact in two
	// different spans would merge two moments.
	takenBy := map[string]string{}
	for _, n := range noms {
		span := spanHash(n.SourceIDs)
		for _, id := range n.SourceIDs {
			if _, ok := takenBy[id]; !ok {
				takenBy[id] = span
			}
		}
	}
	for i := range noms {
		n := &noms[i]
		first := -1
		for _, id := range n.SourceIDs {
			if p, ok := pos[id]; ok && (first < 0 || p < first) {
				first = p
			}
		}
		if first < 0 || isPrompt(facts[first]) || anyClaimed(n.SourceIDs, claimed) {
			continue // starts with the person already, unresolvable, or not a fresh moment
		}
		ask := askBefore(facts, first)
		if ask < 0 {
			continue
		}
		id := string(facts[ask].ID)
		span := spans[i]
		if claimed[id] || n.CrossProject || facts[ask].Project != n.Project {
			continue
		}
		if by, ok := takenBy[id]; ok && by != span {
			continue // part of, or already added to, another moment in this scan
		}
		if !mayAdd(span, facts[ask]) {
			continue // the request holds what its rules keep back, or couldn't be checked
		}
		takenBy[id] = span
		n.SourceIDs = append([]string{id}, n.SourceIDs...)
	}
	return noms
}

// askBefore is the index of the nearest prompt before facts[first] in
// the same session, or -1. A fact with no session id has no session
// to match, so nothing is found for it.
func askBefore(facts []types.Fact, first int) int {
	session := facts[first].Metadata["session_id"]
	if session == "" {
		return -1
	}
	for i := first - 1; i >= 0; i-- {
		if facts[i].Metadata["session_id"] != session {
			continue
		}
		if isPrompt(facts[i]) {
			return i
		}
	}
	return -1
}

// isPrompt reports whether f is a message the person typed: a user fact
// that no tool wrote (see the package note above).
func isPrompt(f types.Fact) bool {
	return f.Source == types.SourceUser && f.Metadata["capture"] == ""
}

func anyClaimed(ids []string, claimed map[string]bool) bool {
	for _, id := range ids {
		if claimed[id] {
			return true
		}
	}
	return false
}

// claimedFacts is every fact id a nomination of any status, or a share
// to any target, already accounts for.
func claimedFacts(ib *DB, sharedSources map[string]map[string]string) map[string]bool {
	out := map[string]bool{}
	if items, err := ib.List(""); err == nil {
		for _, it := range items {
			for _, id := range it.SourceIDs {
				out[id] = true
			}
		}
	}
	for _, bySource := range sharedSources {
		for id := range bySource {
			out[id] = true
		}
	}
	return out
}

// requestAllowed is a scan's allow for startAtAsk: the request is read
// on its own against the never-rules first, and added only when the
// check read all of it and says it breaks none. Whether the moment is
// shared at once or staged for review is settled only later (an
// unknown target, or a merge into a staged item, turns an auto-share
// into a draft no share check reads), so every nomination is checked
// alike. A request longer than the check reads, or a failed or
// unreadable check, keeps the request out: the moment then ships as
// the evaluator chose it.
func requestAllowed(l llm.LLM, cfg RulesConfig) func(types.Fact, Nomination) bool {
	return func(ask types.Fact, n Nomination) bool {
		_, target := cfg.ModeFor(n.Rule, n.Project)
		if target == "" {
			target = cfg.DefaultTarget() // where a moment with no target mints
		}
		never := expandedNever(cfg, target)
		if len(never) == 0 {
			return true
		}
		if len(ask.Content) > maxRawChars {
			return false // longer than the check reads, and than a raw share holds
		}
		sig := CheckRaw(l, []types.Fact{ask}, n.Rule, target, cfg.aimedRulesFor(n.Project), never)
		return sig.Judged && len(sig.Leaks) == 0
	}
}

// oneMomentPerRequest keeps each request in at most one moment. The
// evaluator starts every moment at the request that set it going, so
// two moments one request began would both hold it, and sharing a fact
// merges them into one nomination. The first keeps the request; a later
// moment that starts at it, with a different span, loses it.
// Nominations of the same moment aimed at different targets keep it
// alike. A request a nomination the user discarded holds is left out of
// a new moment that starts at it: holding it would drop the new moment
// as a discarded span.
//
// A request here is what startAtAsk would add: a moment's earliest
// fact, typed by the person, in a session. Facts the moments share
// anywhere else still overlap, and overlapping moments merge as before.
func oneMomentPerRequest(noms []Nomination, facts []types.Fact, discarded map[string]bool) []Nomination {
	pos := make(map[string]int, len(facts))
	for i, f := range facts {
		pos[string(f.ID)] = i
	}
	// request is the id of the request n starts at, or "".
	request := func(n Nomination) string {
		first := -1
		for _, id := range n.SourceIDs {
			if p, ok := pos[id]; ok && (first < 0 || p < first) {
				first = p
			}
		}
		if first < 0 || len(n.SourceIDs) < 2 {
			return ""
		}
		if f := facts[first]; isPrompt(f) && f.Metadata["session_id"] != "" {
			return string(f.ID)
		}
		return ""
	}
	rest := func(ids []string, drop string) string {
		return spanHash(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == drop }))
	}
	owner := map[string]string{} // request id -> the rest of the first moment holding it
	for i := range noms {
		n := &noms[i]
		req := request(*n)
		if req == "" {
			continue
		}
		r := rest(n.SourceIDs, req)
		if o, ok := owner[req]; (ok && o != r) || discarded[req] {
			n.SourceIDs = slices.DeleteFunc(n.SourceIDs, func(id string) bool { return id == req })
			continue
		}
		owner[req] = r
	}
	return noms
}

// startsAtRequest reports whether the span ids starts at the person's
// request, as oneMomentPerRequest reads one: its earliest fact (by
// position in facts, the window) is a message the person typed, in a
// session.
func startsAtRequest(ids []string, facts []types.Fact) bool {
	first := -1
	for i, f := range facts {
		if slices.Contains(ids, string(f.ID)) {
			first = i
			break
		}
	}
	if first < 0 {
		return false
	}
	f := facts[first]
	return isPrompt(f) && f.Metadata["session_id"] != ""
}
