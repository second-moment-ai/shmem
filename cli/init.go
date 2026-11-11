package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"

	"regexp"

	"github.com/mattn/go-isatty"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// normalizeHost maps user-supplied --for values to canonical host names.
// Short forms are accepted as silent aliases so users can type whatever
// they remember; the canonical full forms ("claude-code", "codex-cli",
// "gemini-cli") are what get written to logs, metrics, and caller-agent
// stamps so downstream analysis sees one name per host.
func normalizeHost(in string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(in)) {
	case "", "claude-code", "claude":
		return "claude-code", nil
	case "codex-cli", "codex":
		return "codex-cli", nil
	case "gemini-cli", "gemini":
		return "gemini-cli", nil
	case "opencode", "open-code":
		return "opencode", nil
	default:
		return "", fmt.Errorf("unknown host %q (supported: claude-code, codex-cli, gemini-cli, opencode)", in)
	}
}

// resolveBinaryPaths returns the paths to use for shmem and shmem-mcp.
// If both binaries are on PATH, returns short names. Otherwise returns absolute paths.
func resolveBinaryPaths() (shmemCmd, shmemMCP string) {
	shmemCmd = "shmem"
	shmemMCP = "shmem-mcp"

	// If both are on PATH, use short names
	if _, err := exec.LookPath("shmem"); err == nil {
		if _, err := exec.LookPath("shmem-mcp"); err == nil {
			return
		}
	}

	// Fall back to absolute paths next to the running binary
	selfExe, err := os.Executable()
	if err != nil {
		return
	}
	selfExe, err = filepath.EvalSymlinks(selfExe)
	if err != nil {
		return
	}
	selfDir := filepath.Dir(selfExe)

	absShmem := filepath.Join(selfDir, "shmem")
	absMCP := filepath.Join(selfDir, "shmem-mcp")

	if _, err := os.Stat(absShmem); err == nil {
		shmemCmd = absShmem
	}
	if _, err := os.Stat(absMCP); err == nil {
		shmemMCP = absMCP
	}
	return
}

// maybeOfferTelemetry puts the opt-in question once, to a human, and
// takes silence for no.
//
// Three rules it must not break. It only runs on a TTY: a prompt in an
// agent-driven or scripted `shmem install` would hang, and a question
// nobody sees is not consent. It only runs if the user has never
// answered, in either direction. And the default is no — an opt-in
// prompt whose empty answer means yes is an opt-out prompt wearing a
// costume.
func maybeOfferTelemetry(stdin io.Reader, stdout io.Writer) {
	if telemetry.Chosen() {
		return
	}
	f, ok := stdin.(*os.File)
	if !ok || !isatty.IsTerminal(f.Fd()) {
		return
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "One ask: shmem doesn't report any usage back to us unless you say so.")
	fmt.Fprintln(stdout, "If you turn it on, once a day it sends how many facts you have, how")
	fmt.Fprintln(stdout, "often you read them, and which model you use — never their content,")
	fmt.Fprintln(stdout, "your queries, or anything identifying you.")
	fmt.Fprintf(stdout, "  Details: %s\n", telemetryDocsURL)
	fmt.Fprint(stdout, "\nTurn on anonymous usage reporting? [y/N]: ")

	line, err := bufio.NewReader(stdin).ReadString('\n')
	if err != nil {
		return
	}
	if !strings.HasPrefix(strings.ToLower(strings.TrimSpace(line)), "y") {
		fmt.Fprintln(stdout, "Left off. Change your mind any time: shmem admin telemetry on")
		return
	}
	if err := telemetry.Enable(); err != nil {
		fmt.Fprintf(stdout, "Couldn't save that setting (%v) — leaving it off.\n", err)
		return
	}
	fmt.Fprintln(stdout, "Thank you. Turn it back off any time: shmem admin telemetry off")
}

// detectProviderFromKeys returns the provider implied by which API keys
// are set, or "" if none.
func detectProviderFromKeys() string {
	return qasetup.KeysProvider()
}

// isInteractive reports whether stdin is attached to a real TTY. False
// when stdin is piped, redirected from a file, /dev/null, or otherwise
// non-tty — in which case we must not block on prompts.
//
// Uses isatty rather than os.Stdin.Stat() alone because /dev/null,
// like a terminal, has the ModeCharDevice bit set; a naive Stat check
// can't distinguish a real TTY from </dev/null redirection.
func isInteractive() bool {
	return isatty.IsTerminal(os.Stdin.Fd())
}

// ensureGlobalShmemignore drops a default ~/.shmem/.shmemignore the
// first time `shmem init` runs (issue #118). Subsequent inits noop —
// user customizations stay put. Failure is non-fatal and only logs;
// `shmem init` shouldn't fail just because we couldn't write a
// best-effort credential filter.
func ensureGlobalShmemignore() {
	created, path, err := ignore.EnsureGlobalDefault()
	if err != nil {
		fmt.Fprintf(os.Stderr, "  warning: couldn't write default .shmemignore (%v) — see https://shmem.secondmoment.ai/docs/latest/get-started/#filtering-secrets to add one manually\n", err)
		return
	}
	if created {
		fmt.Printf("  wrote default credential filters to %s\n", path)
	}
}

// writeCallerIdentityToEnv records the author stamp in ~/.shmem/.env so that
// every shmem/shmem-mcp invocation (including hooks) sees the right
// SHMEM_CALLER_USER without needing a command-line env prefix. The agent
// label is deliberately not written here: it differs per caller, so hooks
// pass it as a flag, MCP servers get it from their config or the client's
// handshake, and the CLI detects the agent running it. Existing values in
// the env file are preserved (writeEnvFile updates keys in place), and env
// vars already set in the process override the file (LoadShmemEnv doesn't
// clobber existing values).
func writeCallerIdentityToEnv() error {
	callerUser := currentUser() + "@" + shortHostname()
	if err := writeEnvFile("SHMEM_CALLER_USER", callerUser); err != nil {
		return err
	}
	fmt.Printf("  wrote caller identity to %s\n", config.EnvFilePath())
	return nil
}

// hasExistingShmemConfig reports whether the user has previously
// configured shmem on this machine. Signal: the .env file exists —
// that file is written on every first init (caller identity, provider
// key) and is the cheapest reliable indicator of "this user has used
// shmem before."
//
// Used by initProjectMarker to decide whether to inherit the user's
// existing default project (preferred when they already have facts)
// vs. create a fresh per-cwd project (the legacy default).
func hasExistingShmemConfig() bool {
	_, err := os.Stat(config.EnvFilePath())
	return err == nil
}

// writeShmemProjectFile writes cwd/.shmem/project containing the project name.
// This lets shmem CLI calls from anywhere inside the repo resolve to the right
// project without setting SHMEM_PROJECT in the environment.
func writeShmemProjectFile(cwd, projectName string) error {
	dir := filepath.Join(cwd, ".shmem")
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	path := filepath.Join(dir, "project")
	if err := os.WriteFile(path, []byte(projectName+"\n"), 0644); err != nil {
		return fmt.Errorf("write %s: %w", path, err)
	}
	fmt.Printf("  wrote .shmem/project (project=%s)\n", projectName)
	return nil
}

// writeProviderEnv records a provider choice for BOTH roles:
// SHMEM_QA_PROVIDER (synthesis) and — unless one is already set —
// SHMEM_LLM_PROVIDER (routing). One choice at init covers both. The
// runtime deliberately does NOT fall back QA→routing (that would
// silently provision a cloud routing client for bedrock/vertex users);
// writing both keys makes the choice explicit and user-editable
// instead. See #482.
func writeProviderEnv(provider string) error {
	return qasetup.WriteProvider(provider)
}

// writeEnvFile saves a key=value pair to ~/.shmem/.env.
func writeEnvFile(envVarName, value string) error {
	return config.SetEnvFileValue(envVarName, value)
}

func appendClaudeMDSnippet(path string) error {
	return appendAgentDocSnippet(path, claudeMDSnippet, "CLAUDE.md")
}

func appendClaudeMDSnippetStr(path string, snippet string) error {
	return appendAgentDocSnippet(path, snippet, "CLAUDE.md")
}

// snippetMarkerRe pulls the version+mode marker out of a snippet.
// Markers look like `<!-- shmem-memory-snippet: v3-cli -->` and double
// as both version stamp and mode discriminator. appendAgentDocSnippet
// uses presence/absence of the *exact* marker from the new snippet:
//
//	exact marker in existing file → skip (same version AND same mode)
//	any other marker, or no marker → replace (version bump or mode swap)
//
// To bump version: change the literal in claudeMDSnippet. Older -cli
// markers still match, so notes written by earlier releases are replaced.
var snippetMarkerRe = regexp.MustCompile(`<!-- shmem-memory-snippet: v\d+-(cli|mcp) -->`)

// appendAgentDocSnippet adds shmem's "## Memory (shmem)" section to a
// host-agent's project doc — CLAUDE.md for Claude Code, AGENTS.md for
// OpenAI Codex, GEMINI.md for Gemini CLI. The section is what primes the
// agent to *use* memory (read loop) at session start; hooks alone only
// close the write loop. fileLabel is only used for user-facing log lines.
func appendAgentDocSnippet(path string, snippet string, fileLabel string) error {
	existing := ""
	if data, err := os.ReadFile(path); err == nil {
		existing = string(data)
	}

	if strings.Contains(existing, "## Memory (shmem)") {
		// Same exact marker already on disk — version and mode
		// both match what we'd write, so the file is current.
		newMarker := snippetMarkerRe.FindString(snippet)
		if newMarker != "" && strings.Contains(existing, newMarker) {
			fmt.Printf("  %s already has memory rules at current version — skipped\n", fileLabel)
			return nil
		}
		// Old version (or hand-written) — strip the existing
		// section and re-append the current one. We always
		// remove the whole `## Memory (shmem)` block up to the
		// next `## ` heading (or EOF), so user customizations
		// inside the section are NOT preserved. That's
		// deliberate: keeping a divergent snippet on disk is
		// exactly what creates the "stale primer" problem this
		// PR was meant to fix.
		start := strings.Index(existing, "## Memory (shmem)")
		rest := existing[start+len("## Memory (shmem)"):]
		end := strings.Index(rest, "\n## ")
		if end >= 0 {
			existing = existing[:start] + existing[start+len("## Memory (shmem)")+end+1:]
		} else {
			existing = strings.TrimRight(existing[:start], "\n")
		}
		if err := os.WriteFile(path, []byte(existing), 0644); err != nil {
			return fmt.Errorf("rewrite %s: %w", fileLabel, err)
		}
		fmt.Printf("  upgraded memory rules in %s\n", fileLabel)
	}

	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return fmt.Errorf("open %s: %w", fileLabel, err)
	}
	defer f.Close()

	prefix := "\n"
	if existing == "" {
		prefix = ""
	}

	if _, err := f.WriteString(prefix + snippet); err != nil {
		return fmt.Errorf("append to %s: %w", fileLabel, err)
	}

	if existing == "" {
		fmt.Printf("  created %s with memory rules\n", fileLabel)
	} else {
		fmt.Printf("  appended memory rules to %s\n", fileLabel)
	}
	return nil
}

// --- Settings merge ---

// loadExistingSettings reads and parses settings.json. Returns (nil, nil) when
// the file does not exist (a fresh install). Returns an error when the file
// exists but cannot be parsed — callers must refuse to overwrite in that
// case, since blindly replacing a malformed-but-meaningful file would be
// destructive.
func loadExistingSettings(path string) (map[string]any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var settings map[string]any
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return settings, nil
}

// mergeHooksIntoSettings adds (or refreshes) shmem's hook entries inside
// settings.json without touching anything else. Specifically:
//
//   - Other top-level keys (permissions, env, mcpServers, etc.) are preserved.
//   - Hook events shmem doesn't own (PreToolUse, SessionStart, …) are preserved.
//   - For events shmem does own (UserPromptSubmit, PostToolUse, Stop), the
//     user's other matcher groups stay intact; only shmem's own previous
//     entries are stripped before the current one is appended.
//
// callerAgent is baked into each hook command as `--caller-agent <name>`
// so each tool's facts get the right caller_agent label even when the
// process's SHMEM_CALLER_AGENT disagrees. Pass "" to write hook commands
// without the flag (the hook subcommand then falls back to
// SHMEM_CALLER_AGENT and the agent detected from the environment).
//
// "shmem's own previous entries" are detected by command-string prefix —
// anything starting with `<shmemCmd> hook ` is treated as ours and replaced.
// A user who customizes one of shmem's hook entries (e.g. raises the
// timeout) will lose that customization on re-init.
func mergeHooksIntoSettings(existing map[string]any, shmemCmd, callerAgent string) map[string]any {
	if existing == nil {
		existing = make(map[string]any)
	}

	hooks, _ := existing["hooks"].(map[string]any)
	if hooks == nil {
		hooks = make(map[string]any)
	}

	agentSuffix := ""
	if callerAgent != "" {
		agentSuffix = " --caller-agent " + callerAgent
	}

	shmemEntries := map[string]map[string]any{
		"UserPromptSubmit": {
			"type":          "command",
			"command":       shmemCmd + " hook user-message" + agentSuffix,
			"timeout":       10,
			"statusMessage": "Saving to memory...",
		},
		"PostToolUse": {
			"type":    "command",
			"command": shmemCmd + " hook tool-use" + agentSuffix,
			"timeout": 10,
		},
		"Stop": {
			"type":          "command",
			"command":       shmemCmd + " hook response" + agentSuffix,
			"timeout":       10,
			"statusMessage": "Saving response to memory...",
		},
	}

	for event, entry := range shmemEntries {
		groups, _ := hooks[event].([]any)
		groups = stripShmemHookEntries(groups, shmemCmd)
		groups = append(groups, map[string]any{
			"hooks": []any{entry},
		})
		hooks[event] = groups
	}

	existing["hooks"] = hooks
	return existing
}

// stripShmemHookEntries walks a hook event's matcher groups and removes any
// inner command whose `command` field starts with `<shmemCmd> hook `. Groups
// that end up with zero remaining hooks are dropped entirely.
func stripShmemHookEntries(groups []any, shmemCmd string) []any {
	prefix := shmemCmd + " hook "
	out := make([]any, 0, len(groups))
	for _, g := range groups {
		gm, ok := g.(map[string]any)
		if !ok {
			out = append(out, g)
			continue
		}
		innerHooks, _ := gm["hooks"].([]any)
		kept := make([]any, 0, len(innerHooks))
		for _, h := range innerHooks {
			hm, ok := h.(map[string]any)
			if !ok {
				kept = append(kept, h)
				continue
			}
			cmd, _ := hm["command"].(string)
			if strings.HasPrefix(cmd, prefix) {
				continue
			}
			kept = append(kept, h)
		}
		if len(kept) == 0 {
			continue
		}
		gm["hooks"] = kept
		out = append(out, gm)
	}
	return out
}

// --- Helpers ---

func currentUser() string {
	if u, err := user.Current(); err == nil {
		return u.Username
	}
	if u := os.Getenv("USER"); u != "" {
		return u
	}
	return "user"
}

func shortHostname() string {
	h, err := os.Hostname()
	if err != nil {
		return "localhost"
	}
	if idx := strings.IndexByte(h, '.'); idx >= 0 {
		return h[:idx]
	}
	return h
}

func fileExistsAt(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

var nonAlphanumDash = regexp.MustCompile(`[^a-z0-9-]`)

// sanitizeProjectName converts a directory name into a valid project name.
func sanitizeProjectName(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	name = nonAlphanumDash.ReplaceAllString(name, "-")
	name = strings.Trim(name, "-")
	if name == "" {
		name = "default"
	}
	return name
}

// --- Embedded file contents ---

const claudeMDSnippet = `## Memory (shmem)
<!-- shmem-memory-snippet: v6-mcp -->

This project uses shmem for cross-session memory. Hooks save the conversation
automatically — never call ` + "`" + `add_memory` + "`" + ` unless the user explicitly says "remember this".
When you do write, facts are atomic: one self-contained statement per
` + "`" + `add_memory` + "`" + ` call, carrying its own names and keywords. Retrieval is
keyword-based, so entities buried mid-paragraph in a multi-fact blob become
unfindable — split multi-fact content into separate calls.

### Reading from memory — default-on, not opt-in

**At session start**, before responding to the user's first message, call:
- ` + "`" + `ask_memory({"question": "What was the last thing we worked on in this directory?"})` + "`" + `

Do this every session. The cost of a miss (silently generating an answer that
contradicts memory) is much worse than the cost of a redundant query.

**Trigger phrases.** If the user's message contains any of these, your first
action must be ` + "`" + `ask_memory` + "`" + ` *before* generating a response:
- "where were we", "pick up", "last time", "we discussed", "remember when",
  "per your earlier comment", "as we said"
- A name (person, project, decision, file) you don't have in conversation context
- Historical-state questions ("have we shipped X", "status of Y", "did we decide Z")
- Architectural / design decisions where prior context would matter

**Default to asking when unsure.** The signal to reach for memory is "this
prompt references something not in my visible context," not "the user used a
magic word." If you can't fully ground the answer from what you can see, ask.

Use ` + "`" + `recall_memory` + "`" + ` when you need raw timestamped facts (filtered by ` + "`" + `since` + "`" + `,
` + "`" + `source` + "`" + `, etc.) rather than a synthesized answer.

**Tool preference.** Use the ` + "`" + `ask_memory` + "`" + ` and ` + "`" + `recall_memory` + "`" + ` MCP tools for
retrieval rather than ` + "`" + `shmem ask` + "`" + ` via Bash: the CLI binary is not available in
sandboxed environments (Cowork, containers, hosted deployments). Only if the
shmem MCP tools aren't loaded in this session, fall back to the shell:
` + "`" + `shmem ask "<the question>"` + "`" + ` for an answer, ` + "`" + `shmem query "<keywords>"` + "`" + ` for raw facts.

### Sharing with a team (optional, off by default)

Some setups let the user share memories with teammates, through their shmem
server. Sharing is off until the user turns it on for their account (on their
request, ` + "`" + `set_sharing` + "`" + `; tell them first that the server's LLM provider then
reads their facts); if it's off, every sharing tool refuses with a clear error —
don't work around it. When it's on, the server's scan proposes share-worthy
moments; when a shmem share update appears in your context, relay
it in a sentence or two and offer — but never share anything without the
user's explicit yes in the conversation (or a share rule they set). Reach for
the MCP tools, not the shell: ` + "`" + `share_status` + "`" + ` /
` + "`" + `share_log` + "`" + ` / ` + "`" + `share_show` + "`" + ` to inspect what is (or was) shared and who
can see it, ` + "`" + `share_facts` + "`" + ` to share once the user agrees (the conversation is
the editor — pass their refinements as ` + "`" + `edited_content` + "`" + `), and
` + "`" + `unshare_facts` + "`" + ` to pull something back.
`
