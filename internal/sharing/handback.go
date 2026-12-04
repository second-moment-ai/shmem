package sharing

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A subagent's report reaches a session twice, and both captures carry
// the harness's wrapping around the report itself:
//
//   - the subagent's own hand-back call, a tool fact whose argument is
//     a JSON envelope ({"message":"…"}, the report with its newlines and
//     quotes escaped) followed by the harness's acknowledgement;
//   - the report as the parent session received it, under a frame line
//     telling the model how to treat it, each line indented, the whole
//     sometimes inside an <agent-message> tag pair.
//
// Neither wrapping is anyone's words, and a reader of a shared span
// gets the report harder to read for it. TidyHandback keeps the label
// that says the text is a subagent's hand-back and ships the report
// under it as the subagent wrote it.

const (
	handbackTool  = "[SubagentHandback]"
	handbackFrame = "[Subagent hand-back]"
	// frameEnd closes the frame line; the report starts on the next.
	frameEnd = "The report follows:"
)

// TidyHandback returns content without a hand-back's wrapping, and
// whether it had one: see above. Content of any other shape, or a
// hand-back it can't read with confidence, comes back as it is.
func TidyHandback(f types.Fact) (string, bool) {
	c := strings.TrimSpace(f.Content)
	if rest, ok := strings.CutPrefix(c, handbackTool); ok && f.Source == types.SourceTool {
		if report, ok := envelopeMessage(rest); ok {
			return handbackTool + "\n" + report, true
		}
		return f.Content, false
	}
	if rest, ok := strings.CutPrefix(unwrapAgentMessage(c), handbackFrame); ok {
		frame, report, _ := strings.Cut(rest, "\n")
		if !strings.HasSuffix(strings.TrimSpace(frame), frameEnd) || strings.TrimSpace(report) == "" {
			return f.Content, false
		}
		return handbackFrame + "\n" + dedent(report), true
	}
	return f.Content, false
}

// agentMessageRe matches the tag pair a harness puts around a message
// from another agent, the framed report included. The inside is group 1.
var agentMessageRe = regexp.MustCompile(`(?s)^<agent-message(?:\s[^>]*)?>\n?(.*?)\n?</agent-message>$`)

// unwrapAgentMessage is c without an agent-message tag pair around all
// of it; c as it is when there is none.
func unwrapAgentMessage(c string) string {
	if m := agentMessageRe.FindStringSubmatch(c); m != nil {
		return strings.TrimLeft(m[1], "\r\n")
	}
	return c
}

// envelopeMessage reads a hand-back call's argument: a JSON object
// whose "message" is the report. What follows the object is the
// harness's reply to the call, and goes unless it is something else
// than JSON objects (then the shape isn't the one known here).
func envelopeMessage(arg string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(arg))
	var env struct {
		Message string `json:"message"`
	}
	if err := dec.Decode(&env); err != nil || strings.TrimSpace(env.Message) == "" {
		return "", false
	}
	for dec.More() {
		var reply map[string]any
		if err := dec.Decode(&reply); err != nil {
			return "", false
		}
	}
	return strings.TrimSpace(env.Message), true
}

// dedent removes the indentation every non-blank line of s shares, and
// the space around s.
func dedent(s string) string {
	lines := strings.Split(strings.TrimRight(s, " \t\r\n"), "\n")
	indent := -1
	for _, l := range lines {
		if strings.TrimSpace(l) == "" {
			continue
		}
		n := len(l) - len(strings.TrimLeft(l, " \t"))
		if indent < 0 || n < indent {
			indent = n
		}
	}
	for i, l := range lines {
		if strings.TrimSpace(l) == "" {
			lines[i] = ""
		} else {
			lines[i] = strings.TrimRight(l[indent:], " \t\r")
		}
	}
	return strings.TrimSpace(strings.Join(lines, "\n"))
}
