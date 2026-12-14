package cli

import (
	"testing"

	"github.com/spf13/cobra"
)

// resolveCallerAgent precedence: --caller-agent flag wins over the
// SHMEM_CALLER_AGENT env var, env wins over empty. The third-tier env
// fallback is the explicit contract that lets legacy installs and
// hand-edited configs keep stamping the right agent without re-running
// `shmem init`.
func TestResolveCallerAgent_FlagBeatsEnv(t *testing.T) {
	t.Setenv("SHMEM_CALLER_AGENT", "from-env")

	cmd := &cobra.Command{}
	cmd.Flags().String("caller-agent", "", "")
	if err := cmd.Flags().Set("caller-agent", "from-flag"); err != nil {
		t.Fatalf("set flag: %v", err)
	}

	if got := resolveCallerAgent(cmd); got != "from-flag" {
		t.Errorf("flag should win over env: got %q, want from-flag", got)
	}
}

func TestResolveCallerAgent_EnvFallback(t *testing.T) {
	t.Setenv("SHMEM_CALLER_AGENT", "from-env")

	cmd := &cobra.Command{}
	cmd.Flags().String("caller-agent", "", "")
	// flag not set — should fall through to env

	if got := resolveCallerAgent(cmd); got != "from-env" {
		t.Errorf("env should be used when flag is empty: got %q, want from-env", got)
	}
}

// clearAgentEnv removes the variables agents set on the commands they run,
// so a test sees a plain terminal even when the suite runs under an agent.
func clearAgentEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{"SHMEM_CALLER_AGENT", "CLAUDECODE", "AI_AGENT", "CODEX_THREAD_ID", "CODEX_SESSION_ID", "GROK_HOOK_EVENT", "GROK_AGENT"} {
		t.Setenv(k, "")
	}
}

func TestResolveCallerAgent_CLIWhenNothingSet(t *testing.T) {
	clearAgentEnv(t)

	cmd := &cobra.Command{}
	cmd.Flags().String("caller-agent", "", "")

	if got := resolveCallerAgent(cmd); got != "cli" {
		t.Errorf("expected cli when no flag, env or agent, got %q", got)
	}
}

func TestResolveCallerAgent_DetectsAgent(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("CODEX_THREAD_ID", "thread")

	cmd := &cobra.Command{}
	cmd.Flags().String("caller-agent", "", "")

	if got := resolveCallerAgent(cmd); got != "codex-cli" {
		t.Errorf("expected the detected agent, got %q", got)
	}
}

// Grok Build runs Claude Code's hooks too, so a hook command tagged for
// Claude can be running under Grok. Grok's hook marker decides.
func TestResolveCallerAgent_GrokHookBeatsFlag(t *testing.T) {
	clearAgentEnv(t)
	t.Setenv("GROK_HOOK_EVENT", "stop")

	cmd := &cobra.Command{}
	cmd.Flags().String("caller-agent", "", "")
	if err := cmd.Flags().Set("caller-agent", "claude-code"); err != nil {
		t.Fatalf("set flag: %v", err)
	}

	if got := resolveCallerAgent(cmd); got != "grok" {
		t.Errorf("a hook run by Grok should be labeled grok, got %q", got)
	}
}

// Sanity: passing "" to mergeHooksIntoSettings produces hook commands
// with no --caller-agent suffix. This is the legacy/back-compat path
// for callers that don't yet know the agent label.
func TestMergeHooks_NoAgentSuffixWhenAgentEmpty(t *testing.T) {
	merged := mergeHooksIntoSettings(nil, "shmem", "")
	hooks := merged["hooks"].(map[string]any)
	groups := hooks["UserPromptSubmit"].([]any)
	cmds := commandsIn(groups[0])
	if len(cmds) != 1 || cmds[0] != "shmem hook user-message" {
		t.Errorf(`expected bare "shmem hook user-message" with no agent suffix, got %q`, cmds)
	}
}

// The agent label is baked into every event's hook command, not just
// one. Easy to regress if a future event gets the suffix forgotten.
func TestMergeHooks_AgentSuffixOnAllEvents(t *testing.T) {
	merged := mergeHooksIntoSettings(nil, "shmem", "claude-code")
	hooks := merged["hooks"].(map[string]any)
	for _, event := range []string{"UserPromptSubmit", "PostToolUse", "Stop"} {
		groups := hooks[event].([]any)
		cmds := commandsIn(groups[0])
		if len(cmds) != 1 {
			t.Fatalf("event %s: expected 1 command, got %d", event, len(cmds))
		}
		want := " --caller-agent claude-code"
		if !endsWith(cmds[0], want) {
			t.Errorf("event %s: command %q does not end with %q", event, cmds[0], want)
		}
	}
}

func endsWith(s, suffix string) bool {
	return len(s) >= len(suffix) && s[len(s)-len(suffix):] == suffix
}
