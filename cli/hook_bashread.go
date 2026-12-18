package cli

import (
	"encoding/json"
	"path/filepath"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// claimBashRead finds the `shmem ask` / `shmem query` reads an agent's
// Bash tool call made and claims them for the call: a CLI read records
// its activity_log row with no tool-use id, since it cannot know which
// call ran it, and the PostToolUse hook, which knows the call's id, its
// session and its command, writes the id on the row
// (usage.ClaimCLIReads). The row is updated directly; the store is not
// opened. It returns the reads it claimed, which make the capture a read
// whatever its command says (see readfact's package comment); nil for
// another tool, or when usage recording is off.
//
// It runs for every Bash call, not only those whose command names a read,
// so a read made by a script, a function, a make target or another
// program is found too. A read the command names is claimed by its
// question's hash; one whose question the shell computes ($(...), say),
// and the one read of a command that names none, are claimed only when
// they are the lone unclaimed read in the window (see usage.JoinCLIRead).
func claimBashRead(toolName string, toolInput json.RawMessage, toolUseID, sessionID, cwd string) []usage.ClaimedRead {
	if toolName != "Bash" || toolUseID == "" {
		return nil
	}
	var in struct {
		Command string `json:"command"`
	}
	if json.Unmarshal(toolInput, &in) != nil {
		return nil
	}
	var hashes []string
	for _, q := range bashReadQueries(in.Command) {
		hashes = append(hashes, usage.HashCLIJoin(q))
	}
	unseen := len(hashes) == 0
	if unseen {
		hashes = []string{""}
	}
	return usage.ClaimCLIReads(projects.GetActiveDBPath(), toolUseID, sessionID, usage.HashCwd(cwd), hashes, unseen)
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
