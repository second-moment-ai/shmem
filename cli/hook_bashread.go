package cli

import (
	"encoding/json"
	"path/filepath"
	"regexp"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// shmemReadCmd matches a shell command that runs `shmem ask` or
// `shmem query`, bare, by path, or after other commands.
var shmemReadCmd = regexp.MustCompile(`(^|[\s;&|(/])shmem\s+(ask|query)\b`)

// isHookShellTool reports whether a PostToolUse payload's tool is an
// agent's shell, with the command line in its input's "command": Claude
// Code's Bash, or Grok Build's run_terminal_command.
func isHookShellTool(name string) bool {
	return name == "Bash" || name == "run_terminal_command"
}

// joinBashRead attributes a `shmem ask` / `shmem query` an agent ran
// through its Bash tool to that tool call. The CLI read recorded its
// activity_log row with no tool-use id but with a hash of its question;
// the PostToolUse hook knows the call's id, the agent's session and the
// command, from which it parses the question (see bashReadQueries). The
// row is updated directly (usage.RecordCLIReadJoin); the store is not
// opened.
func joinBashRead(toolName string, toolInput json.RawMessage, toolUseID, sessionID, cwd string) {
	if !isHookShellTool(toolName) || toolUseID == "" {
		return
	}
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(toolInput, &in) != nil || !shmemReadCmd.MatchString(in.Command) {
		return
	}
	// One join per invocation, matched on its question's hash; "" (an
	// invocation that could not be parsed) falls back to the lone read
	// waiting in the session, if there is exactly one.
	var hashes []string
	for _, q := range bashReadQueries(in.Command) {
		hashes = append(hashes, usage.HashCLIJoin(q))
	}
	usage.RecordCLIReadJoin(projects.GetActiveDBPath(), toolUseID, sessionID, usage.HashCwd(cwd), hashes)
}

// isDupMessage reports whether the store at dbPath already holds a fact
// of source from the message extra's message-tree keys name in sessionID
// (for a tool-use hook's fact, the tool call, whatever its source: an
// AskUserQuestion answer is a user fact; for a prompt whose entry was not
// found, the same parent and prompt text): a resumed session or replayed hook
// delivering it again. One or two read-only indexed lookups; the store is
// not loaded.
func isDupMessage(dbPath, sessionID string, source types.Source, extra map[string]string) bool {
	k := store.MessageKey{
		Session:   sessionID,
		Source:    source,
		MessageID: extra[types.MetaMessageID],
	}
	if id := extra[types.MetaToolUseID]; id != "" {
		k.ToolUseID = id
	} else if source != types.SourceTool {
		k.ParentMessageID, k.PromptHash = extra[types.MetaParentMessageID], extra[types.MetaPromptHash]
	}
	return store.HasMessageFact(filepath.Join(dbPath, "facts"), k)
}
