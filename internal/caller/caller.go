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

// DetectAgent names the coding agent whose environment this process runs
// in, from the variables agents set on the commands they run, or returns ""
// when there is none.
func DetectAgent(getenv func(string) string) string {
	if UnderGrokHook(getenv) {
		return Grok
	}
	// The other agents before Claude Code: one started inside a Claude
	// Code session inherits Claude's variables, but only it sets its own.
	if getenv("CODEX_THREAD_ID") != "" || getenv("CODEX_SESSION_ID") != "" {
		return Codex
	}
	if getenv("GEMINI_CLI") == "1" {
		return Gemini
	}
	if getenv("PI_CODING_AGENT") == "true" {
		return Pi
	}
	if getenv("GROK_AGENT") == "1" {
		return Grok
	}
	if getenv("CLAUDECODE") == "1" || strings.HasPrefix(getenv("AI_AGENT"), "claude-code") {
		return ClaudeCode
	}
	return ""
}

// UnderGrokHook reports whether this process is a hook Grok Build started:
// Grok sets GROK_HOOK_EVENT on every hook it runs, and on nothing else.
func UnderGrokHook(getenv func(string) string) bool {
	return getenv("GROK_HOOK_EVENT") != ""
}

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
