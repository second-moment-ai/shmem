// Package caller works out which agent is behind a shmem invocation, for the
// caller_agent label stamped on facts and activity.
package caller

import (
	"os"
	"strings"
)

// Labels for the agents shmem can recognize, matching what their hooks pass
// as --caller-agent, and for a person at a terminal.
const (
	ClaudeCode = "claude-code"
	Codex      = "codex-cli"
	Gemini     = "gemini-cli"
	Pi         = "pi"
	Grok       = "grok"
	CLI        = "cli"
)

// LegacyEnvDefault is the label `shmem init` used to write into the global
// env file. Applied to every process, it labeled terminal use, other agents
// and unconfigured MCP clients as Claude Code, so the env loader ignores
// exactly this value from that file.
const LegacyEnvDefault = ClaudeCode

// agentEnv is how DetectAgent recognizes each agent: a variable the agent
// sets on the commands it runs, and the values that mean it is there. The
// other agents come before Claude Code: one started inside a Claude Code
// session inherits Claude's variables, but only it sets its own.
var agentEnv = []struct {
	agent string
	key   string
	match func(string) bool
}{
	// A hook Grok Build runs, whatever else its session inherited.
	{Grok, grokHookEnv, nonEmpty},
	{Codex, "CODEX_THREAD_ID", nonEmpty},
	{Codex, "CODEX_SESSION_ID", nonEmpty},
	{Gemini, "GEMINI_CLI", equals("1")},
	{Pi, "PI_CODING_AGENT", equals("true")},
	{Grok, "GROK_AGENT", equals("1")},
	{ClaudeCode, "CLAUDECODE", equals("1")},
	{ClaudeCode, "AI_AGENT", hasPrefix("claude-code")},
}

func nonEmpty(v string) bool               { return v != "" }
func equals(want string) func(string) bool { return func(v string) bool { return v == want } }
func hasPrefix(pre string) func(string) bool {
	return func(v string) bool { return strings.HasPrefix(v, pre) }
}

// DetectAgent names the coding agent whose environment this process runs
// in, from the variables agents set on the commands they run, or returns ""
// when there is none.
func DetectAgent(getenv func(string) string) string {
	for _, e := range agentEnv {
		if e.match(getenv(e.key)) {
			return e.agent
		}
	}
	return ""
}

// DetectionEnv lists the variables DetectAgent reads. Tests clear them so
// that running inside an agent session doesn't change what they see.
func DetectionEnv() []string {
	keys := make([]string, 0, len(agentEnv))
	for _, e := range agentEnv {
		keys = append(keys, e.key)
	}
	return keys
}

// UnderGrokHook reports whether this process is a hook Grok Build started:
// Grok sets GROK_HOOK_EVENT on every hook it runs, and on nothing else.
func UnderGrokHook(getenv func(string) string) bool {
	return getenv(grokHookEnv) != ""
}

// grokHookEnv is the variable Grok Build sets on every hook it runs.
const grokHookEnv = "GROK_HOOK_EVENT"

// ResolveHook is Resolve for a `shmem hook` invocation. Grok Build runs the
// hooks in Claude Code's and Cursor's settings as well as its own, so a hook
// command that names another agent can still be running under Grok; there
// Grok's own marker decides, over the flag and SHMEM_CALLER_AGENT.
func ResolveHook(flag string, getenv func(string) string) (string, Source) {
	if UnderGrokHook(getenv) {
		return Grok, FromDetected
	}
	return Resolve(flag, getenv)
}

// Source says where a resolved label came from.
type Source string

const (
	FromFlag     Source = "flag"
	FromEnv      Source = "SHMEM_CALLER_AGENT"
	FromDetected Source = "detected agent"
	FromDefault  Source = "default"
)

// Resolve picks the label for a CLI invocation: an explicit flag, then
// SHMEM_CALLER_AGENT, then the agent detected from the environment, then
// CLI for a person at a terminal.
func Resolve(flag string, getenv func(string) string) (string, Source) {
	if flag != "" {
		return flag, FromFlag
	}
	if v := getenv("SHMEM_CALLER_AGENT"); v != "" {
		return v, FromEnv
	}
	if a := DetectAgent(getenv); a != "" {
		return a, FromDetected
	}
	return CLI, FromDefault
}

// Agent is Resolve for the current process with no flag.
func Agent() string {
	a, _ := Resolve("", os.Getenv)
	return a
}
