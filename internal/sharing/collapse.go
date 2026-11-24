package sharing

import (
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

// maxToolCallChars bounds the kept call. An MCP call's arguments can
// run long, and the call is all that's kept.
const maxToolCallChars = 300

// ToolOutputOmitted marks where a collapsed tool fact's output was.
const ToolOutputOmitted = "[output omitted]"

// CollapseTool returns a tool fact's content with its output left out:
// the call line, clipped, then ToolOutputOmitted when there was output.
func CollapseTool(content string) string {
	call, output, _ := strings.Cut(strings.TrimSpace(content), "\n")
	call = strings.TrimSpace(call)
	if len(call) > maxToolCallChars {
		cut := maxToolCallChars
		for cut > 0 && !utf8.RuneStart(call[cut]) {
			cut--
		}
		call = strings.TrimSpace(call[:cut]) + " …"
	}
	if strings.TrimSpace(output) == "" {
		return call
	}
	return call + "\n" + ToolOutputOmitted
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
// and paths scrubbed when p.ScrubPaths is (see ScrubPaths); otherwise
// the content as stored.
func (p Publisher) ShipContent(f types.Fact) string {
	return p.scrub(p.collapsed(f))
}

// collapsed is f's content with its tool output left out when p
// collapses it: what the share filters read, before paths are scrubbed,
// so a .shmemignore rule written against a home path still fires.
func (p Publisher) collapsed(f types.Fact) string {
	if p.CollapseTools && IsToolCall(f) {
		return CollapseTool(f.Content)
	}
	return f.Content
}

// scrub is s with its paths scrubbed when p scrubs them.
func (p Publisher) scrub(s string) string {
	if p.ScrubPaths {
		return ScrubPaths(s)
	}
	return s
}

// Unscrubbed is p without the path scrub: what a nominated span is
// redacted or narrated from, so the facts it mints keep their paths
// until they are shared, where the share filters read them first.
func (p Publisher) Unscrubbed() Publisher {
	p.ScrubPaths = false
	return p
}
