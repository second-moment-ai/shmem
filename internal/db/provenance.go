package db

import (
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// UserBoostProvenance values (RecallExperiment.UserBoostProvenance).
const (
	// UserBoostPerson boosts only user-source facts a person typed.
	UserBoostPerson = "person"
	// UserBoostAgentMessage boosts only user-source facts that are a
	// message from another agent, the reverse of UserBoostPerson, to show
	// which part of the boost moves the ranking.
	UserBoostAgentMessage = "agent-message"
)

// userTurnOrigin says where the text of a user turn came from, as far as
// its leading structure shows.
type userTurnOrigin int

const (
	originPerson       userTurnOrigin = iota // typed by a person (the default)
	originAgentMessage                       // a message or hand-back from another agent or session
	originNotification                       // a task or system notification
	originHarness                            // other harness-injected text (a scheduled prompt, shell output)
)

// Leading tags of user turns that a harness, not a person, wrote. Capture
// stores every UserPromptSubmit prompt as source "user", and Claude Code
// delivers these as prompts. This list is a stand-in for provenance that
// capture should record (the turn's origin, from the harness's own
// transcript markers) rather than something retrieval should read from
// content; it is kept to the harness's fixed wrappers.
var (
	agentMessageTags = []string{"agent-message", "cross-session-message"}
	notificationTags = []string{"task-notification", "side-sessions-event", "ci-monitor-event"}
	harnessTags      = []string{"scheduled-task", "bash-input"}
	// notificationHeaders are bracketed header lines that open a notice.
	notificationHeaders = []string{"[Cross-session idle notice]"}
)

// classifyUserTurn reads the origin of a user turn from its leading
// structure: a known harness wrapper tag or header at the very start. Any
// other text, including a wrapper that carries text the person typed (an
// artifact comment, pasted content), counts as typed by a person.
func classifyUserTurn(content string) userTurnOrigin {
	s := strings.TrimLeft(content, " \t\r\n")
	switch {
	case hasLeadingTag(s, agentMessageTags):
		return originAgentMessage
	case hasLeadingTag(s, notificationTags):
		return originNotification
	case hasLeadingTag(s, harnessTags):
		return originHarness
	}
	for _, h := range notificationHeaders {
		if strings.HasPrefix(s, h) {
			return originNotification
		}
	}
	return originPerson
}

// hasLeadingTag reports whether s opens with <name> or <name ...> for one
// of names.
func hasLeadingTag(s string, names []string) bool {
	if !strings.HasPrefix(s, "<") {
		return false
	}
	for _, n := range names {
		rest, ok := strings.CutPrefix(s[1:], n)
		if ok && rest != "" && (rest[0] == '>' || rest[0] == ' ') {
			return true
		}
	}
	return false
}

// userBoosted reports whether a fact with this source and content takes the
// keyword index's user boost under provenance mode ("" is production).
//
// Production boosts a user-sourced fact, and also any fact whose content
// carries the "[user]" tag (the benchmark turn formatting), which catches
// tool output and replies that merely quote it. Under a provenance mode
// only the source counts, and then only for the origin the mode names.
func userBoosted(source types.Source, content, provenance string) bool {
	switch provenance {
	case UserBoostPerson:
		return source == types.SourceUser && classifyUserTurn(content) == originPerson
	case UserBoostAgentMessage:
		return source == types.SourceUser && classifyUserTurn(content) == originAgentMessage
	}
	return source == types.SourceUser || strings.Contains(strings.ToLower(content), "[user]")
}

// PersonTyped reports whether a fact with this source and content is a user
// turn a person typed, as UserBoostPerson reads it. Harnesses use it to
// sort labelled evidence by origin; retrieval does not call it.
func PersonTyped(source types.Source, content string) bool {
	return userBoosted(source, content, UserBoostPerson)
}
