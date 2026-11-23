// Package injected recognises turns that an agent harness delivers to the
// model as user-role messages although no person typed them: messages from
// other agents, task and session notifications, and scheduled runs.
//
// Capture paths use it to keep such turns out of source=user, which is meant
// to hold only what the person said. Retrieval uses it to withhold the user
// boost from facts that were stored as user before the capture fix.
package injected

import "strings"

// Kind says who wrote a user-role turn.
type Kind int

const (
	// Human is a turn the person typed, or one with no injected framing.
	Human Kind = iota
	// Agent is a message from another agent or session, or a subagent's
	// hand-back. It carries real content, so capture keeps it, but not as
	// the user's words.
	Agent
	// Harness is a notification or a scheduled run: framing with nothing the
	// person said. Capture drops it.
	Harness
)

// String returns the name used in fact metadata ("origin").
func (k Kind) String() string {
	switch k {
	case Agent:
		return "agent"
	case Harness:
		return "harness"
	default:
		return "human"
	}
}

// marker is a prefix that opens an injected turn.
type marker struct {
	prefix string
	// tag means prefix is an opening XML tag name ("<agent-message"), so it
	// must be followed by '>', '/', or whitespace: attributes are allowed,
	// a longer tag name is not.
	tag  bool
	kind Kind
}

// markers are matched against the start of the trimmed content. Claude Code
// writes these today; Codex has its own list (cli/import_codex.go).
var markers = []marker{
	{"Another Claude session sent a message:", false, Agent},
	{"<agent-message", true, Agent},
	{"<cross-session-message", true, Agent},
	{"[Subagent hand-back]", false, Agent},

	{"<task-notification", true, Harness},
	{"<side-sessions-event", true, Harness},
	{"<ci-monitor-event", true, Harness},
	{"<scheduled-task", true, Harness},
	{"[Cross-session idle notice]", false, Harness},
}

// HarnessTags are the XML blocks a harness wraps around a turn with nothing
// the person said: notifications, scheduled runs, and system reminders.
// Capture strips them before classifying, so a typed prompt delivered after
// one is still recognised, and a turn that was nothing but them is empty.
var HarnessTags = []string{
	"system-reminder",
	"task-notification",
	"side-sessions-event",
	"ci-monitor-event",
	"scheduled-task",
}

// Classify reports who wrote content, from its opening framing alone. Only a
// prefix counts, so a real prompt that mentions a tag mid-sentence stays
// Human.
func Classify(content string) Kind {
	s := strings.TrimSpace(content)
	for _, m := range markers {
		if !strings.HasPrefix(s, m.prefix) {
			continue
		}
		if m.tag && !tagBoundary(s[len(m.prefix):]) {
			continue
		}
		return m.kind
	}
	return Human
}

// IsInjected reports whether content opens with injected framing.
func IsInjected(content string) bool { return Classify(content) != Human }

// tagBoundary reports whether rest, the text after an opening tag's name,
// ends the name: '>', '/', whitespace, or end of input.
func tagBoundary(rest string) bool {
	if rest == "" {
		return true
	}
	switch rest[0] {
	case '>', '/', ' ', '\t', '\n', '\r':
		return true
	}
	return false
}
