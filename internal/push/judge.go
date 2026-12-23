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
	From    string // the teammate who shared it; "" for the user's own memory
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

Facts marked "shared by" come from a teammate. The agent cannot have seen them, so a teammate's newer decision or finding that conflicts with what the agent is doing is a strong reason to interrupt; name the teammate in the note. The same holds when the activity is the user stating a plan, promise or decision that contradicts a teammate's fact: interrupt (as "reversed_decision", or "constraint" for a promise or deadline) so the two people can settle it.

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
		label := c.When.UTC().Format("2006-01-02")
		if c.From != "" {
			label += ", shared by " + c.From
		}
		fmt.Fprintf(&b, "[%d] (%s) %s\n", i+1, label, strings.ReplaceAll(content, "\n", " "))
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
	collab := false
	for _, n := range notes {
		collab = collab || n.Kind.IsCollab()
		if n.FactID != "" {
			fmt.Fprintf(&b, "\n- [%s %s, fact %s] %s", n.ID, n.Kind, n.FactID, n.Text)
		} else {
			fmt.Fprintf(&b, "\n- [%s %s] %s", n.ID, n.Kind, n.Text)
		}
	}
	if collab {
		b.WriteString("\n" + collabFooter)
	}
	return b.String()
}

// Share is one share a teammate made, for the digest.
type Share struct {
	By    string // who shared it
	Space string // where it was shared
	Title string // the share's title line
	Facts int    // how many facts it carried
}

// maxDigestShares is how many shares the digest names; the rest are
// counted.
const maxDigestShares = 5

// maxTitleChars bounds one share's title in the digest.
const maxTitleChars = 90

// DigestNote is the once-a-session line on what teammates shared since
// a cutoff that bears on the session: who shared what, where, by title
// only, out of total shares, and how to read more. nil when none bears
// on it.
func DigestNote(shares []Share, total int, since time.Time) *Note {
	if len(shares) == 0 {
		return nil
	}
	day := since.UTC().Format("2006-01-02")
	var b strings.Builder
	fmt.Fprintf(&b, "Of %d share(s) by teammates since %s, these may bear on this task: ", max(total, len(shares)), day)
	for i, sh := range shares {
		if i == maxDigestShares {
			fmt.Fprintf(&b, "; and %d more", len(shares)-maxDigestShares)
			break
		}
		if i > 0 {
			b.WriteString("; ")
		}
		title := sh.Title
		if r := []rune(title); len(r) > maxTitleChars {
			title = string(r[:maxTitleChars]) + "…"
		}
		fmt.Fprintf(&b, "%s shared %q in %s", sh.By, title, sh.Space)
	}
	fmt.Fprintf(&b, ". Titles only; to read one, ask shmem about it (`shmem ask` or the ask_memory tool).")
	return &Note{ID: newID(), Kind: KindDigest, Text: b.String(), Trigger: "session", Created: time.Now().UTC()}
}

// UsableTitle reports whether a share title says anything: not empty
// and not a block of harness markup (an artifact or system tag).
func UsableTitle(t string) bool {
	t = strings.TrimSpace(t)
	return t != "" && !strings.HasPrefix(t, "<")
}

// DigestPrompt asks which teammates' shares, by title, a coding agent
// doing activity should hear about. The default is none.
func DigestPrompt(activity string, shares []Share) string {
	var b strings.Builder
	b.WriteString(`A coding agent is starting on a task. Teammates recently shared the items below to the team's memory. Pick only the items the agent would clearly want to know about before doing this task: ones about the same component, decision, experiment or problem. Not ones that merely share a word or a general topic. Most of the time the right answer is none.

The task:
<activity>
`)
	b.WriteString(activity)
	b.WriteString("\n</activity>\n\nShared items:\n")
	for i, sh := range shares {
		fmt.Fprintf(&b, "[%d] %s: %s\n", i+1, sh.By, strings.ReplaceAll(sh.Title, "\n", " "))
	}
	b.WriteString("\nReply with JSON only: an array of item numbers, at most 3, e.g. [2] or []. Reply [] if none clearly applies.")
	return b.String()
}

// ParsePicks reads the digest judge's reply: the picked shares, in the
// order given, ignoring numbers out of range and repeats.
func ParsePicks(reply string, shares []Share) []Share {
	i, j := strings.Index(reply, "["), strings.LastIndex(reply, "]")
	if i < 0 || j <= i {
		return nil
	}
	var nums []int
	if json.Unmarshal([]byte(reply[i:j+1]), &nums) != nil {
		return nil
	}
	var out []Share
	seen := map[int]bool{}
	for _, n := range nums {
		if n < 1 || n > len(shares) || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, shares[n-1])
		if len(out) == 3 {
			break
		}
	}
	return out
}

// NewID is a fresh note id.
func NewID() string { return newID() }

func newID() string {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return "p-" + hex.EncodeToString(b[:])
}
