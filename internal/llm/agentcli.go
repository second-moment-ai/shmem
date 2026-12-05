package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Agent-CLI providers answer through a coding agent the user already has
// installed and signed in — `claude -p` or `codex exec` — so shmem can
// synthesize answers on a machine with no API key, billed to the user's
// existing agent subscription. They are a fallback: a dedicated key is
// faster and doesn't spend the user's agent quota, so `shmem install`
// only picks one when nothing else is available, and says so.
//
// Every invocation runs with the agent's own hooks and MCP servers
// disabled where the CLI allows it, and with SHMEM_INCOGNITO set in case
// a hook fires anyway. Without that,
// the headless session would fire shmem's capture hooks and save the
// QA prompt — retrieved memories included — back into memory as a new
// conversation.

const (
	// ProviderClaudeCLI answers through `claude -p` (Claude Code).
	ProviderClaudeCLI = "claude-cli"
	// ProviderCodexCLI answers through `codex exec` (OpenAI Codex CLI).
	ProviderCodexCLI = "codex-cli"

	// incognitoEnv makes `shmem hook` skip capture (see saveToMemory).
	incognitoEnv = "SHMEM_INCOGNITO"

	// agentCLITimeout bounds one headless call. QA prompts can carry
	// ~150K tokens of context; a cold agent start plus a long synthesis
	// fits comfortably, and a wedged CLI still fails instead of hanging.
	agentCLITimeout = 3 * time.Minute

	// agentCLIStatusTimeout bounds the sign-in status check. It costs no
	// model call, but a cold start of the CLI on a busy machine can take
	// several seconds, and a timeout reads as signed out: ask would then
	// report no LLM and status would call a working setup dead.
	agentCLIStatusTimeout = 20 * time.Second

	agentCLISystemPrompt = "You are a text-completion backend for a memory tool. Follow the instructions in the user message exactly and reply with only the requested text. Do not use tools."
)

// AgentCLIBinary returns the executable an agent-CLI provider runs.
func AgentCLIBinary(provider string) string {
	switch provider {
	case ProviderClaudeCLI:
		return "claude"
	case ProviderCodexCLI:
		return "codex"
	}
	return ""
}

// AgentCLILabel is the product name shown to users for an agent-CLI provider.
func AgentCLILabel(provider string) string {
	switch provider {
	case ProviderClaudeCLI:
		return "Claude Code"
	case ProviderCodexCLI:
		return "Codex"
	}
	return provider
}

// IsAgentCLIProvider reports whether provider answers through an agent CLI.
func IsAgentCLIProvider(provider string) bool {
	return provider == ProviderClaudeCLI || provider == ProviderCodexCLI
}

// AgentCLINetworkMarkedOff reports whether an inherited Codex command
// sandbox says its network is off. It is a hint, not proof: Codex sets
// the marker whenever its policy lacks full network access, which
// includes proxy allowlists and approved escalated runs that do reach
// the network. So the call is still tried, and the marker only shapes
// the error when the call fails the way a cut-off network does. Session
// markers alone (CLAUDECODE, CODEX_THREAD_ID) say nothing either way.
func AgentCLINetworkMarkedOff(provider string) bool {
	return IsAgentCLIProvider(provider) && os.Getenv("CODEX_SANDBOX_NETWORK_DISABLED") == "1"
}

// looksLikeNoNetwork reports whether an agent CLI's failure output reads
// like it could not reach its service at all.
func looksLikeNoNetwork(out string) bool {
	out = strings.ToLower(out)
	for _, m := range []string{
		"network", "connection", "connect", "dns", "resolve", "lookup",
		"enotfound", "econnrefused", "econnreset", "etimedout", "eai_again",
		"unreachable", "timed out", "timeout", "stream disconnected",
		"error sending request", "fetch failed",
	} {
		if strings.Contains(out, m) {
			return true
		}
	}
	return false
}

type agentCLISandboxError struct{ provider, cause string }

func (e *agentCLISandboxError) Error() string {
	return fmt.Sprintf("%s could not reach its service, and this Codex command sandbox marks its network as off (CODEX_SANDBOX_NETWORK_DISABLED=1): %s. "+
		"Run `shmem ask` from a regular terminal outside the agent session, or add an API key to %s and run "+
		"`shmem install --provider anthropic` (or openai, gemini, openrouter) somewhere with network access.", e.provider, e.cause, envFileHint())
}

// AgentCLILLM implements LLM by shelling out to an agent CLI.
type AgentCLILLM struct {
	BaseLLM
	Provider string
	Model    string // passed as --model / -m when set
}

// NewAgentCLILLM returns an LLM backed by the named agent CLI. It fails
// fast when the binary isn't on PATH, so a misconfigured provider surfaces
// at construction rather than on the first question.
func NewAgentCLILLM(provider, model string) (*AgentCLILLM, error) {
	bin := AgentCLIBinary(provider)
	if bin == "" {
		return nil, fmt.Errorf("unknown agent CLI provider %q", provider)
	}
	if _, err := exec.LookPath(bin); err != nil {
		return nil, fmt.Errorf("%s: `%s` is not on PATH", provider, bin)
	}
	if model == "" && provider == ProviderClaudeCLI {
		// Answers should take seconds, and each one spends the user's
		// plan; Haiku is shmem's default QA tier elsewhere too.
		model = "haiku"
	}
	l := &AgentCLILLM{Provider: provider, Model: model}
	l.Call = l.call
	return l, nil
}

// CanGenerate is always true: free-form generation is all these offer.
func (l *AgentCLILLM) CanGenerate() bool { return true }

// Generate sends prompt through the agent CLI.
func (l *AgentCLILLM) Generate(prompt string) (string, error) {
	return l.call(prompt, false)
}

func (l *AgentCLILLM) call(prompt string, _ bool) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), agentCLITimeout)
	defer cancel()

	// Each call runs in a fresh private directory, removed afterward.
	// These are agents: they read instructions (AGENTS.md, CLAUDE.md)
	// from their working directory and the directories above it up to
	// the nearest repo, so no directory on that path may be one another
	// user can write, as /tmp is. The user's cache dir isn't, and an
	// empty .git makes the work dir its own repo root, where the walk
	// stops.
	workDir, err := agentWorkDir()
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(workDir)

	var cmd *exec.Cmd
	var outFile string
	switch l.Provider {
	case ProviderClaudeCLI:
		args := []string{"-p",
			// No user/project settings means no hooks; no MCP servers
			// means no shmem-mcp spawned per question; no tools keeps it
			// a pure completion.
			"--setting-sources", "",
			"--strict-mcp-config",
			"--tools", "",
			"--disable-slash-commands",
			"--no-session-persistence",
			"--system-prompt", agentCLISystemPrompt,
			"--output-format", "text",
		}
		if l.Model != "" {
			args = append(args, "--model", l.Model)
		}
		cmd = exec.CommandContext(ctx, "claude", args...)
	case ProviderCodexCLI:
		outFile = filepath.Join(workDir, "reply.txt")
		args := []string{"exec",
			"--skip-git-repo-check",
			"--sandbox", "read-only",
			"--ephemeral",
			// As for claude: no hooks, and not shmem's own MCP server,
			// which the user's config registers. It would start per
			// question and, told by AGENTS.md to recall at session
			// start, ask shmem again from inside the answer.
			"-c", "features.hooks=false",
			"-c", "mcp_servers.shmem.enabled=false",
			"-o", outFile,
		}
		if l.Model != "" {
			args = append(args, "-m", l.Model)
		}
		args = append(args, "-")
		cmd = exec.CommandContext(ctx, "codex", args...)
	default:
		return "", fmt.Errorf("unknown agent CLI provider %q", l.Provider)
	}

	cmd.Dir = workDir
	cmd.Env = append(os.Environ(), incognitoEnv+"=1")
	cmd.Stdin = strings.NewReader(prompt)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		out := lastLines(stderr.String()+stdout.String(), 3)
		if ctx.Err() != nil {
			if AgentCLINetworkMarkedOff(l.Provider) {
				return "", &agentCLISandboxError{provider: l.Provider, cause: "timed out after " + agentCLITimeout.String()}
			}
			return "", fmt.Errorf("%s timed out after %s", l.Provider, agentCLITimeout)
		}
		if AgentCLINetworkMarkedOff(l.Provider) && looksLikeNoNetwork(out) {
			return "", &agentCLISandboxError{provider: l.Provider, cause: out}
		}
		return "", fmt.Errorf("%s failed: %w: %s", l.Provider, err, out)
	}
	if outFile != "" {
		data, err := os.ReadFile(outFile)
		if err != nil {
			return "", fmt.Errorf("%s: read reply: %w", l.Provider, err)
		}
		return strings.TrimSpace(string(data)), nil
	}
	return strings.TrimSpace(stdout.String()), nil
}

// AgentCLISignedIn reports whether the agent CLI for provider is installed
// and signed in, using the CLI's own status command (no model call).
func AgentCLISignedIn(provider string) bool {
	bin := AgentCLIBinary(provider)
	if bin == "" {
		return false
	}
	if _, err := exec.LookPath(bin); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), agentCLIStatusTimeout)
	defer cancel()
	switch provider {
	case ProviderClaudeCLI:
		out, err := exec.CommandContext(ctx, bin, "auth", "status").Output()
		if err != nil {
			return false
		}
		var st struct {
			LoggedIn bool `json:"loggedIn"`
		}
		return json.Unmarshal(out, &st) == nil && st.LoggedIn
	case ProviderCodexCLI:
		out, err := exec.CommandContext(ctx, bin, "login", "status").CombinedOutput()
		return err == nil && strings.Contains(string(out), "Logged in")
	}
	return false
}

// lastLines returns the last n non-empty lines of s, joined by " | ".
func lastLines(s string, n int) string {
	var lines []string
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			lines = append(lines, ln)
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, " | ")
}

// agentWorkDir makes a fresh 0700 directory for one agent-CLI call under
// the user's cache dir (falling back to ~/.cache), never under the
// shared temp dir, with an empty .git that ends an agent's upward search
// for instruction files there.
func agentWorkDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil || base == "" {
		home, herr := os.UserHomeDir()
		if herr != nil {
			return "", fmt.Errorf("no private directory for the agent CLI: %w", herr)
		}
		base = filepath.Join(home, ".cache")
	}
	parent := filepath.Join(base, "shmem", "agent")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp(parent, "call-")
	if err != nil {
		return "", err
	}
	if err := os.Mkdir(filepath.Join(dir, ".git"), 0o700); err != nil {
		os.RemoveAll(dir)
		return "", err
	}
	return dir, nil
}
