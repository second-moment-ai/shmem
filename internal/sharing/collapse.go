package sharing

import (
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

// ShipContent is f's content as a share by p would ship it, before the
// share filters run: a tool fact collapsed when p.CollapseTools is set,
// otherwise the content as stored.
func (p Publisher) ShipContent(f types.Fact) string {
	if p.CollapseTools && f.Source == types.SourceTool {
		return CollapseTool(f.Content)
	}
	return f.Content
}
