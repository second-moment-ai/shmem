package db

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/injected"
	"github.com/second-moment-ai/shmem/internal/types"
)

// UserBoostProvenance values (RecallExperiment.UserBoostProvenance).
const (
	// UserBoostPerson boosts only user-source facts a person typed. Production
	// already withholds the boost from injected turns (injected.IsInjected),
	// so this mode differs from it only in ignoring the "[user]" content tag
	// on facts of other sources.
	UserBoostPerson = "person"
	// UserBoostAgentMessage boosts only user-source facts that are a
	// message from another agent, the reverse of UserBoostPerson, to show
	// which part of the boost moves the ranking.
	UserBoostAgentMessage = "agent-message"
)

// userBoosted reports whether a fact with this source and content takes the
// keyword index's user boost under provenance mode ("" is production).
//
// Production boosts a user-sourced fact, and also any fact whose content
// carries the "[user]" tag (the benchmark turn formatting), unless the
// content opens with injected framing: a turn the harness delivered as a
// user message that no person typed. Under a provenance mode only the source
// counts, and then only for the origin the mode names.
func userBoosted(source types.Source, content, provenance string) bool {
	switch provenance {
	case UserBoostPerson:
		return source == types.SourceUser && injected.Classify(content) == injected.Human
	case UserBoostAgentMessage:
		return source == types.SourceUser && injected.Classify(content) == injected.Agent
	}
	if injected.IsInjected(content) {
		return false
	}
	return source == types.SourceUser || strings.Contains(strings.ToLower(content), "[user]")
}

// PersonTyped reports whether a fact with this source and content is a user
// turn a person typed, as UserBoostPerson reads it. Harnesses use it to
// sort labelled evidence by origin; retrieval does not call it.
func PersonTyped(source types.Source, content string) bool {
	return userBoosted(source, content, UserBoostPerson)
}
