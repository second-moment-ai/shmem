package sharing

import (
	"encoding/json"
	"path/filepath"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/second-moment-ai/shmem/internal/types"
)

// A tool fact is the call on its first line ("[Bash] go test ./...")
// and what the tool returned below it. In a nominated span the call is
// what a reader needs, to see what the agent did; the output is mostly
// noise (file contents, JSON, logs) and carries whatever the tool
// printed: home-directory paths, session ids, author lines from git.
// Collapsing a tool fact keeps the call and marks the output as left
// out, so the reader knows there was some.
//
// Some calls carry text the agent wrote, not output: a commit message, a
// PR or issue body, or a comment passed in a heredoc, and a document
// written with Write. That text is often the outcome itself, so a
// collapsed call keeps it (see authored).

// maxToolCallChars bounds the kept call. An MCP call's arguments can
// run long, and the call is all that's kept.
const maxToolCallChars = 300

// ToolOutputOmitted marks where a collapsed tool fact's output was.
const ToolOutputOmitted = "[output omitted]"

// maxAuthoredChars bounds the authored text a collapsed call keeps.
const maxAuthoredChars = 4000

// CollapseTool returns a tool fact's content with its output left out:
// the call line, clipped; then the text the call carried that the agent
// wrote (a heredoc's body, a prose document written), if any; then
// ToolOutputOmitted when there was output beyond it.
func CollapseTool(content string) string {
	call, output, _ := strings.Cut(strings.TrimSpace(content), "\n")
	call = strings.TrimSpace(call)
	text, rest := authored(call, output)
	call = clip(call, maxToolCallChars)
	out := call
	if text != "" {
		out += "\n" + clip(text, maxAuthoredChars)
	}
	if strings.TrimSpace(rest) != "" {
		out += "\n" + ToolOutputOmitted
	}
	return out
}

// clip cuts s to at most n bytes at a rune boundary, marking the cut.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimSpace(s[:cut]) + " …"
}

// heredocRe finds a heredoc on a call line: <<EOF, <<'EOF', <<"EOF",
// <<-EOF. The tag is in group 1.
var heredocRe = regexp.MustCompile(`<<-?\s*['"]?([A-Za-z_][A-Za-z0-9_]*)['"]?`)

// writesProseRe matches a call that sends text people read: a commit
// message, a PR, issue or release body or comment, or a prose file
// written with cat or tee. A heredoc feeding anything else (a script for
// python or sh) is code, and stays collapsed.
var writesProseRe = regexp.MustCompile(`\bgit\s+commit\b|\bgh\s+(pr|issue|release)\s+\w+|\bgh\s+api\b.*\bbody\b|\b(cat|tee)\b.*?(>{1,2}|\btee\s+(-a\s+)?)\s*\S+\.(md|markdown|txt|rst|adoc)\b`)

// openMessageRe matches a call line that ends inside a double-quoted
// message: git commit -m "Subject, gh pr create --body "First line. The
// text the line holds after the quote is in group 1.
var openMessageRe = regexp.MustCompile(`\s(?:-[a-zA-Z]*[mb]|--message|--body|--notes)[= ]"((?:[^"\\]|\\.)*)$`)

// closeQuoteRe finds the first double quote a backslash doesn't escape.
var closeQuoteRe = regexp.MustCompile(`^((?:[^"\\]|\\.)*)"`)

// quotedMessage is authored for a prose call whose message is a quoted
// string running over several lines rather than a heredoc: the lines up
// to the closing quote are the message (after its first line, which the
// call line already shows), and what follows that line is the rest.
// Without a closing quote the message can't be told from the output.
func quotedMessage(call, after string) (text, rest string) {
	if !openMessageRe.MatchString(call) {
		return "", after
	}
	lines := strings.Split(after, "\n")
	for i, l := range lines {
		m := closeQuoteRe.FindStringSubmatch(l)
		if m == nil {
			continue
		}
		body := append(append([]string{}, lines[:i]...), m[1])
		return strings.TrimSpace(strings.Join(body, "\n")), strings.Join(lines[i+1:], "\n")
	}
	return "", after
}

// proseExt are the file kinds whose written text is prose a reader
// wants; code and data stay collapsed.
var proseExt = map[string]bool{".md": true, ".markdown": true, ".txt": true, ".rst": true, ".adoc": true}

// authored splits what follows a call line into the text the agent wrote
// for the call and the rest (output, or the command after a heredoc).
// It finds the body of a heredoc that sends prose (writesProseRe), up to
// its terminator line, a quoted message that runs past the call line
// (quotedMessage), and a prose file written with Write (whose text follows the call line, or sits in
// a JSON object's "content" in older captures). Anything else has no
// authored text: all of it is rest.
func authored(call, after string) (text, rest string) {
	if strings.HasPrefix(call, "[Bash]") {
		if !writesProseRe.MatchString(call) {
			return "", after
		}
		m := heredocRe.FindStringSubmatch(call)
		if m == nil {
			return quotedMessage(call, after)
		}
		lines := strings.Split(after, "\n")
		for i, l := range lines {
			if strings.TrimSpace(l) == m[1] {
				return strings.TrimSpace(strings.Join(lines[:i], "\n")), strings.Join(lines[i+1:], "\n")
			}
		}
		return "", after // no terminator: can't tell the body from the output
	}
	if path, ok := strings.CutPrefix(call, "[Write] "); ok && proseExt[strings.ToLower(filepath.Ext(strings.TrimSpace(path)))] {
		body := strings.TrimSpace(after)
		if strings.HasPrefix(body, "{") {
			var w struct {
				Content string `json:"content"`
			}
			if json.Unmarshal([]byte(body), &w) != nil {
				return "", after
			}
			body = strings.TrimSpace(w.Content)
		}
		return body, ""
	}
	return "", after
}

// AuthoredLen is how much of a tool call's content a collapse keeps
// from the front: the call line and the authored text after it, as far
// as it ships (0 past the call line when there is none). The evaluator
// reads a call at least this far, so nothing that ships goes unread.
func AuthoredLen(content string) int {
	call, output, _ := strings.Cut(strings.TrimSpace(content), "\n")
	text, _ := authored(strings.TrimSpace(call), output)
	if text == "" {
		return len(call)
	}
	return len(call) + 1 + min(len(text), maxAuthoredChars)
}

// Bare reports whether s, a tool call as collapsed, is the call alone:
// no authored text and no output kept, only the call line and the mark.
func Bare(s string) bool {
	for i, l := range strings.Split(strings.TrimSpace(s), "\n") {
		if i > 0 && strings.TrimSpace(l) != ToolOutputOmitted {
			return false
		}
	}
	return true
}

// toolCallRe matches a captured tool call's first line: the tool's
// name in brackets ("[Bash]", "[mcp__server__tool]"), then its input.
var toolCallRe = regexp.MustCompile(`^\[[^\]\s]+\]( |$)`)

// IsToolCall reports whether f is a captured tool call whose output
// can be left out. Not every tool fact is one: an imported file's
// paragraphs and a gateway's tool results are stored as tool facts too,
// and a subagent's report is the agent speaking; all ship whole.
func IsToolCall(f types.Fact) bool {
	if f.Source != types.SourceTool || f.Metadata["source_file"] != "" || types.IsSubagentReport(f) {
		return false
	}
	return toolCallRe.MatchString(strings.TrimSpace(f.Content))
}

// ShipContent is f's content as a share by p would ship it, before the
// share filters run: a tool call collapsed when p.CollapseTools is set,
// and paths and private links scrubbed when p.ScrubPaths is (see
// ScrubPaths, ScrubLinks). Either also unwraps a subagent's hand-back
// (see TidyHandback). Otherwise the content as stored.
func (p Publisher) ShipContent(f types.Fact) string {
	return p.scrub(p.collapsed(f))
}

// collapsed is f's content with its tool output left out when p
// collapses it: what the share filters read, before paths are scrubbed,
// so a .shmemignore rule written against a home path still fires.
func (p Publisher) collapsed(f types.Fact) string {
	// A stand-in a redaction or a share filter minted already holds a
	// call as shipped: collapsing it again would lose a heredoc's body,
	// whose terminator the first collapse dropped.
	if f.Metadata[redactedByKey] != "" {
		return f.Content
	}
	if p.CollapseTools && IsToolCall(f) {
		return CollapseTool(f.Content)
	}
	return p.tidied(f)
}

// tidied is f's content without a subagent hand-back's wrapping when p
// ships a nominated span (see TidyHandback); otherwise as stored.
func (p Publisher) tidied(f types.Fact) string {
	if p.CollapseTools || p.ScrubPaths || p.TidyHandbacks {
		c, _ := TidyHandback(f)
		return c
	}
	return f.Content
}

// LeavesOut reports whether p ships f without part of what it holds:
// a tool call's output left out, or its call or authored text clipped.
// The path and link scrub doesn't count: it rewrites, and what it
// drops says nothing about the work, and neither does unwrapping a
// subagent's hand-back.
func (p Publisher) LeavesOut(f types.Fact) bool {
	return strings.TrimSpace(p.collapsed(f)) != strings.TrimSpace(p.tidied(f))
}

// scrub is s with its paths and its private links scrubbed when p
// scrubs them (see ScrubPaths, ScrubLinks).
func (p Publisher) scrub(s string) string {
	if p.ScrubPaths {
		return ScrubLinks(ScrubPaths(s))
	}
	return s
}

// Unscrubbed is p without the path and link scrub: what a nominated
// span is redacted or narrated from, so the facts it mints keep their
// paths and links until they are shared, where the share filters read
// them first.
func (p Publisher) Unscrubbed() Publisher {
	p.TidyHandbacks = p.TidyHandbacks || p.ScrubPaths
	p.ScrubPaths = false
	return p
}
