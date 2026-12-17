package types

import "strings"

// subagentTools are the tools whose result is another agent's own
// words: the agent it started reporting back. Such a call is stored as
// a tool fact, but what it carries is agent speech, not tool output.
var subagentTools = []string{"[Agent]", "[SubagentHandback]"}

// IsSubagentReport reports whether f is a subagent's report: a tool
// fact for one of subagentTools.
func IsSubagentReport(f Fact) bool {
	if f.Source != SourceTool {
		return false
	}
	c := strings.TrimSpace(f.Content)
	for _, name := range subagentTools {
		if rest, ok := strings.CutPrefix(c, name); ok && (rest == "" || rest[0] == ' ' || rest[0] == '\n') {
			return true
		}
	}
	return false
}

// Speaker is who f's words belong to: its Source, except that a
// subagent's report is the agent speaking (SourceLLM).
func Speaker(f Fact) Source {
	if IsSubagentReport(f) {
		return SourceLLM
	}
	return f.Source
}

// MetaNarrated marks a fact that paraphrases what happened (a line of a
// narrated record shmem drafted), as opposed to anyone's own words.
const MetaNarrated = "narrated"

// IsNarrated reports whether f is marked MetaNarrated.
func IsNarrated(f Fact) bool { return f.Metadata[MetaNarrated] == "true" }

// MetaSubagentID is the subagent a captured fact came from, when the
// harness says (Claude Code's agent_id on a hook fired inside a subagent).
// A subagent shares its parent's session_id, so this is what tells the two
// apart.
const MetaSubagentID = "subagent_id"

// MetaTranscriptPath is the harness's transcript file for the session a
// fact was captured in, home-relative.
const MetaTranscriptPath = "transcript_path"

// Message-tree keys (Claude Code only): the transcript entry a captured
// fact came from, its parent entry (the previous captured-kind message in
// the chain), and for a tool fact the harness's tool-use id. A subagent's
// facts also carry the tool-use id of the Agent/Task call that spawned the
// subagent, which links the subagent's tree under that call. Like
// session_id they are capture bookkeeping, not content.
const (
	MetaMessageID       = "message_id"
	MetaParentMessageID = "parent_message_id"
	MetaToolUseID       = "tool_use_id"
	MetaParentToolUseID = "parent_tool_use_id"

	// MetaResponseID is the id of the model response the fact's transcript
	// entry belongs to (the entry's message.id). Claude Code writes one
	// entry per content block, each with its own uuid, so the tool calls
	// and text of one response have different message_ids but share this.
	MetaResponseID = "response_id"

	// MetaPromptHash is a hash of a captured prompt's text. With the
	// parent message it identifies a prompt whose own transcript entry was
	// not yet written, so a re-delivered prompt is still recognised.
	MetaPromptHash = "prompt_hash"

	// MetaReplyHash is a hash of a captured reply's text, in the same
	// form as MetaPromptHash. Claude Code writes the reply's transcript
	// entry after its Stop hook runs, so a reply fact never has a
	// message_id; the next prompt, whose hook reads the reply's entry,
	// finds the reply fact by this hash instead.
	MetaReplyHash = "reply_hash"

	// MetaParentFactID is the id of the fact captured from the parent
	// entry, found when the fact is captured by keys that do not depend on
	// the transcript being up to date: the parent tool call's tool-use id,
	// or the parent prompt's hash. Claude Code writes a prompt to the
	// transcript only after its UserPromptSubmit hook returns, so a prompt
	// fact never has a message_id, and parent_message_id alone cannot reach
	// it.
	MetaParentFactID = "parent_fact_id"
)
