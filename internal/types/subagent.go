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
