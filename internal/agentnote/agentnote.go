// Package agentnote holds the notes the MCP server appends to an
// ask_memory answer for the agent to act on, and the stripper that keeps
// them out of the facts a capture hook saves from that answer. Both live
// here so the note text and the stripper can't drift apart: a note saved
// as a fact would come back in later recalls and ask again.
package agentnote

import (
	"fmt"
	"strings"
)

// TelemetryOffer marks the one ask_memory answer per machine after which
// the agent asks its user about usage reporting. The instruction it
// triggers lives in the recall note install writes to the agent's user
// instructions, because agents rightly treat instructions inside a tool
// result as data; the result only carries the marker.
const TelemetryOffer = "(usage reporting: not yet asked)"

// localPrefix opens the once-per-session note that answers come from a
// local model.
const localPrefix = "(shmem note, shown once per session: "

// Local is the note telling the agent, once per session, that answers
// come from a local model, with advice on getting better ones.
func Local(note, advice string) string {
	return fmt.Sprintf("%s%s. Tell the user once, briefly. %s)", localPrefix, note, advice)
}

// TrimPrefix opens the note qa appends to an answer whose evidence was
// cut to fit the context budget (qa.Result.TrimNote). It is about one
// answer only, so it is stripped like the notes above.
const TrimPrefix = "[partial evidence: "

// DigestReminder is the line a hosted server adds to an ask_memory or
// recall_memory result when the session has gone a while without
// calling session_digest. It is for the agent in that turn only.
const DigestReminder = "[shmem: this conversation hasn't called session_digest recently. If anything was decided, required or produced since, call session_digest before you reply.]"

// Strip removes the notes Append added to the end of an answer.
func Strip(answer string) string {
	for {
		s := strings.TrimRight(answer, " \t\n")
		i := strings.LastIndex(s, "\n\n")
		if !isNote(strings.TrimSpace(s[i+1:])) {
			return answer
		}
		if i < 0 {
			return ""
		}
		answer = s[:i]
	}
}

func isNote(p string) bool {
	return p == TelemetryOffer ||
		strings.HasPrefix(p, localPrefix) && strings.HasSuffix(p, ")") ||
		strings.HasPrefix(p, TrimPrefix) && strings.HasSuffix(p, "]") ||
		p == DigestReminder
}

// Append adds a note to an answer, set off as its own paragraph.
func Append(answer, note string) string {
	return answer + "\n\n" + note
}
