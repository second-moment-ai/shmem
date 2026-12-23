package push

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Candidate is a recalled fact the judge may turn into a note.
type Candidate struct {
	FactID  string
	When    time.Time
	Content string
}

// maxCandidateChars keeps one long fact from crowding the judge prompt.
const maxCandidateChars = 600

// JudgePrompt asks whether any candidate fact should interrupt an agent
// doing activity. The bar is deliberately high: the prompt's default is
// to say nothing.
func JudgePrompt(activity string, cands []Candidate) string {
	var b strings.Builder
	b.WriteString(`You watch a coding agent's session and decide whether something from the team's memory must interrupt it right now.

Interrupt ONLY for one of these:
- "constraint": the agent is about to break a constraint or requirement recorded in memory.
- "reversed_decision": the agent is about to undo or contradict a decision recorded in memory, and shows no sign of knowing it.
- "stale_assumption": the agent relies on something that memory shows has since changed.

Never interrupt with merely related or helpful context, a summary, or reassurance. If a fact only might matter, do not interrupt. Most of the time the right answer is no interrupt at all.

What the agent is doing now:
<activity>
`)
	b.WriteString(activity)
	b.WriteString("\n</activity>\n\nFacts from memory:\n")
	for i, c := range cands {
		content := c.Content
		if len(content) > maxCandidateChars {
			content = content[:maxCandidateChars] + "…"
		}
		fmt.Fprintf(&b, "[%d] (%s) %s\n", i+1, c.When.UTC().Format("2006-01-02"), strings.ReplaceAll(content, "\n", " "))
	}
	b.WriteString(`
Reply with JSON only: an array of interrupts, each {"fact": <number>, "kind": "<kind>", "note": "<one sentence to the agent naming the conflict, the fact's date, and what to check>"}. At most 2. Reply [] for no interrupt.`)
	return b.String()
}

type verdict struct {
	Fact int    `json:"fact"`
	Kind Kind   `json:"kind"`
	Note string `json:"note"`
}

// maxNotes is the most notes one check may produce.
const maxNotes = 2

// ParseVerdicts turns the judge's reply into notes, dropping anything
// malformed: an unknown kind, an out-of-range fact, an empty note, or a
// fact already pushed to the session.
func ParseVerdicts(reply string, cands []Candidate, pushed map[string]bool, trigger string) []Note {
	reply = strings.TrimSpace(reply)
	if i, j := strings.Index(reply, "["), strings.LastIndex(reply, "]"); i >= 0 && j > i {
		reply = reply[i : j+1]
	} else {
		return nil
	}
	var vs []verdict
	if json.Unmarshal([]byte(reply), &vs) != nil {
		return nil
	}
	var notes []Note
	seen := map[string]bool{}
	for _, v := range vs {
		if !v.Kind.Valid() || v.Fact < 1 || v.Fact > len(cands) || strings.TrimSpace(v.Note) == "" {
			continue
		}
		id := cands[v.Fact-1].FactID
		if pushed[id] || seen[id] {
			continue
		}
		seen[id] = true
		notes = append(notes, Note{
			ID:      newID(),
			Kind:    v.Kind,
			Text:    strings.TrimSpace(v.Note),
			FactID:  id,
			Trigger: trigger,
			Created: time.Now().UTC(),
		})
		if len(notes) == maxNotes {
			break
		}
	}
	return notes
}

// Format renders notes as the additionalContext a hook hands the agent:
// one line each, with the note id and the source fact, so the agent can
// check the fact and a later pass can tell whether the note was used.
func Format(notes []Note) string {
	if len(notes) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("shmem push (unrequested, from memory; verify before acting — `shmem share show <fact>` prints the source):")
	for _, n := range notes {
		fmt.Fprintf(&b, "\n- [%s %s, fact %s] %s", n.ID, n.Kind, n.FactID, n.Text)
	}
	return b.String()
}

func newID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "p-" + hex.EncodeToString(b[:])
}
