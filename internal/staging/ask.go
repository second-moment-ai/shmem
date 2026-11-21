package staging

import "github.com/second-moment-ai/shmem/internal/types"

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

// startAtAsk extends each nomination in noms (resolved against facts,
// the window in order) back to the user message that began it. claimed
// holds fact ids other nominations or shares already account for.
// Nominations of the same moment (the same span, aimed at different
// targets) are extended alike.
func startAtAsk(noms []Nomination, facts []types.Fact, claimed map[string]bool) []Nomination {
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
		span := spanHash(n.SourceIDs)
		if claimed[id] || n.CrossProject || facts[ask].Project != n.Project {
			continue
		}
		if by, ok := takenBy[id]; ok && by != span {
			continue // part of, or already added to, another moment in this scan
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
