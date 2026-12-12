package cli

import (
	"encoding/json"
	"regexp"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/usage"
)

// shmemReadCmd matches a shell command that runs `shmem ask` or
// `shmem query`, bare, by path, or after other commands.
var shmemReadCmd = regexp.MustCompile(`(^|[\s;&|(/])shmem\s+(ask|query)\b`)

// joinBashRead attributes a `shmem ask` / `shmem query` an agent ran
// through its Bash tool to that tool call. The CLI read recorded its
// activity_log row with no tool-use id but with a hash of its question;
// the PostToolUse hook knows the call's id, the agent's session and the
// command, from which it parses the question (see bashReadQueries). The
// row is updated directly (usage.RecordCLIReadJoin); the store is not
// opened.
func joinBashRead(toolName string, toolInput json.RawMessage, toolUseID, sessionID, cwd string) {
	if toolName != "Bash" || toolUseID == "" {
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
		hashes = append(hashes, usage.HashQuery(q))
	}
	usage.RecordCLIReadJoin(projects.GetActiveDBPath(), toolUseID, sessionID, usage.HashCwd(cwd), hashes)
}
