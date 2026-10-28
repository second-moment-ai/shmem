package cli

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"regexp"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"golang.org/x/term"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/ignore"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

func newInitCmd() *cobra.Command {
	var forHost string
	var mcp bool
	var global bool
	var isolate bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Set up shmem for an agent (defaults to Claude Code in the current project)",
		Long: `Configures automatic memory capture for an agent. Defaults to Claude
Code in the current project: writes .claude/settings.json (hooks) and
CLAUDE.md (memory rules), plus a .shmem/project marker so reads route
to this project.

Pick the host with --for:
  --for claude-code   (default) Claude Code
  --for codex-cli     OpenAI Codex CLI
  --for gemini-cli    Gemini CLI
  --for opencode      OpenCode

Pick the scope with --global:
  (no flag)   project: writes the agent's project doc + a .shmem/project
              marker in the cwd. Hooks live in the project (Claude Code)
              or stay user-level idempotently (Codex, Gemini — those
              CLIs only look at user-level hook configs).
  --global    user-level only: writes hooks (and the agent's user-level
              doc) to ~/.<agent>/ so every session captures memory
              regardless of cwd. Useful for multi-directory harnesses
              like Cowork.

Transport variants (mutually exclusive with --global):
  --mcp       (Claude Code only) configure a local MCP server for
              Claude Desktop / clients without shell access

To sync this machine with a remote shmem server, first run
` + "`" + `shmem remote add origin <url> --token <token>` + "`" + ` and then run
` + "`" + `shmem init` + "`" + ` as usual — the hosted-sync layer activates
automatically when a default remote is configured.

Run from your project root (project scope) or from anywhere (--global).`,
		RunE: func(cmd *cobra.Command, args []string) error {
			host, err := normalizeHost(forHost)
			if err != nil {
				return err
			}
			if mcp && host != "claude-code" {
				return fmt.Errorf("--mcp only applies to --for claude-code")
			}
			if global && mcp {
				return fmt.Errorf("--global cannot be combined with --mcp")
			}

			// Drop a default ~/.shmem/.shmemignore on first init regardless
			// of host (issue #118). Idempotent + non-fatal on failure.
			ensureGlobalShmemignore()

			switch host {
			case "claude-code":
				if global {
					return runInitClaudeCodeGlobal()
				}
				return runInit(mcp, isolate)
			case "codex-cli":
				if global {
					return runInitCodexGlobal()
				}
				return runInitCodexProject(isolate)
			case "gemini-cli":
				if global {
					return runInitGeminiGlobal()
				}
				return runInitGeminiProject(isolate)
			case "opencode":
				if global {
					return runInitOpenCodeGlobal()
				}
				return runInitOpenCodeProject(isolate)
			default:
				return fmt.Errorf("unsupported host %q (supported: claude-code, codex-cli, gemini-cli, opencode)", host)
			}
		},
	}
	cmd.Flags().StringVar(&forHost, "for", "", "Agent host: claude-code (default) | codex-cli | gemini-cli | opencode")
	cmd.Flags().BoolVar(&global, "global", false, "User-level install (hooks at ~/.<agent>/) instead of project-scoped")
	cmd.Flags().BoolVar(&mcp, "mcp", false, "Claude Code only: configure a local MCP server (for Claude Desktop)")
	cmd.Flags().BoolVar(&skipImportPrompt, "no-import", false, "Skip the post-setup offer to import existing agent history")
	cmd.Flags().BoolVar(&isolate, "isolate", false, "Give this directory its own project even if shmem is already configured on this machine. Default (without --isolate) is to inherit the user's existing default project so `shmem ask` queries pre-existing facts.")
	return cmd
}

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

func runInit(mcpMode, isolate bool) error {
	reader := bufio.NewReader(os.Stdin)

	fmt.Println("shmem init — Claude Code project setup")
	fmt.Println()
	fmt.Println("This command is specifically for Claude Code (.claude/settings.json hooks +")
	fmt.Println("CLAUDE.md memory rules). If you're configuring shmem for a different agent:")
	fmt.Println("  shmem install --auto           # auto-detect host + provider")
	fmt.Println("  shmem install --for gemini-cli # Gemini CLI")
	fmt.Println("  shmem install --for codex-cli  # Codex CLI")
	fmt.Println()

	shmemCmd, shmemMCP := resolveBinaryPaths()
	if shmemCmd != "shmem" {
		fmt.Printf("Note: shmem is not on your PATH. Using absolute paths:\n")
		fmt.Printf("  shmem:     %s\n", shmemCmd)
		fmt.Printf("  shmem-mcp: %s\n", shmemMCP)
		fmt.Println()
	}

	cwd, _ := os.Getwd()

	// Derive project name from directory
	projectName := sanitizeProjectName(filepath.Base(cwd))

	// Existing-config-mirror: if the user already has shmem set up on this
	// machine, don't create a fresh standalone project for this cwd by
	// default — let it inherit their default project so `shmem ask` from
	// here queries their existing facts. --isolate opts out and forces
	// the per-cwd project (and project marker).
	if _, err := initProjectMarker(cwd, projectName, isolate); err != nil {
		return err
	}

	// Write caller identity into ~/.shmem/.env so hooks don't need to bake it
	// into their command prefix. Both shmem and shmem-mcp load this file on
	// startup, so every invocation sees the right SHMEM_CALLER_* values.
	if err := writeCallerIdentityToEnv(); err != nil {
		return err
	}

	// Ensure QA provider is configured (issue #130). Pre-v0.2.3 only the
	// --mcp path prompted for this, so every default `shmem init` left
	// users unconfigured; auto-detect at runtime saved key-having users
	// quietly but new users fell through to ollama with no signal. This
	// call writes to .env and returns the resolved cfg so writeMCPJSON
	// (if --mcp) can populate the server's env block.
	cfg, err := ensureProviderConfigured(reader)
	if err != nil {
		return err
	}

	// Write MCP config (only in --mcp mode). Merges shmem entry into an
	// existing .mcp.json so other configured servers are never clobbered.
	if mcpMode {
		if err := writeMCPJSON(cwd, shmemMCP, projectName, cfg); err != nil {
			return err
		}
	}

	// Write settings.json with hooks that call shmem directly
	claudeDir := filepath.Join(cwd, ".claude")
	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		return fmt.Errorf("create .claude: %w", err)
	}

	settingsPath := filepath.Join(claudeDir, "settings.json")
	existingSettings, err := loadExistingSettings(settingsPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem init.", settingsPath, err)
	}
	mergedSettings := mergeHooksIntoSettings(existingSettings, shmemCmd, "claude-code")
	settingsData, _ := json.MarshalIndent(mergedSettings, "", "  ")
	if err := os.WriteFile(settingsPath, append(settingsData, '\n'), 0600); err != nil {
		return fmt.Errorf("write settings.json: %w", err)
	}
	fmt.Println("  wrote .claude/settings.json")
	if home, herr := os.UserHomeDir(); herr == nil {
		userSettings := filepath.Join(home, ".claude", "settings.json")
		for event := range hookEventSubcommand {
			if len(shmemHookCommandsForEvent(userSettings, event)) > 0 {
				fmt.Println("  note: user-level shmem hooks found at ~/.claude/settings.json —")
				fmt.Println("        they defer to this project's hooks at runtime, so each event")
				fmt.Println("        is captured once (most specific registration wins)")
				break
			}
		}
	}

	// Append CLAUDE.md snippet
	claudeMDPath := filepath.Join(cwd, "CLAUDE.md")
	snippet := claudeMDSnippetCLI
	if mcpMode {
		snippet = claudeMDSnippet
	}
	if err := appendClaudeMDSnippetStr(claudeMDPath, snippet); err != nil {
		return err
	}

	fmt.Println()
	if mcpMode {
		fmt.Println("Done! Restart Claude Code to activate.")
	} else {
		fmt.Println("Done! Start a new Claude Code session to activate.")
		fmt.Println("No MCP server needed — Claude calls shmem directly.")
	}

	// Detect and offer importable agent history. Surfaces sources that
	// are already on disk (Claude Code transcripts, Cursor chats, etc.)
	// so the user's first `shmem ask` isn't an empty-cup experience.
	// Falls through silently if nothing detected.
	probes := probeImportSources()
	printImportOffer(os.Stdout, probes)
	// Then optionally run them right now if interactive.
	maybeRunImports(os.Stdin, os.Stdout, probes)

	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)

	// Ask once, after setup has succeeded — the only moment where the
	// question is neither an interruption nor a cold open. Fires the
	// milestone afterwards so an opt-in here is counted.
	maybeOfferTelemetry(os.Stdin, os.Stdout)

	telemetry.Activation(telemetry.MilestoneConfigured)

	return nil
}

// maybeOfferTelemetry puts the opt-in question once, to a human, and
// takes silence for no.
//
// Three rules it must not break. It only runs on a TTY: a prompt in an
// agent-driven or scripted `shmem init` would hang, and a question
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

// runInitClaudeCodeGlobal installs shmem hooks at the user level
// (~/.claude/settings.json + ~/.claude/CLAUDE.md) without writing a project
// marker. Useful for multi-directory agents like Cowork, where a single
// install should capture every session and routing should be decided
// per-directory at hook-call time via `.shmem/project` markers the user
// later creates with `shmem init` inside specific project dirs.
func runInitClaudeCodeGlobal() error {
	fmt.Println("shmem init --for claude-code --global — install hooks at ~/.claude/settings.json")
	fmt.Println()

	shmemCmd, _ := resolveBinaryPaths()
	if shmemCmd != "shmem" {
		fmt.Printf("Note: shmem is not on your PATH. Using absolute paths:\n")
		fmt.Printf("  shmem: %s\n", shmemCmd)
		fmt.Println()
	}

	homeDir, err := os.UserHomeDir()
	if err != nil {
		return fmt.Errorf("resolve home dir: %w", err)
	}

	// Make sure the default project exists — globally-installed hooks fall
	// back to it when the hook cwd doesn't walk up to a .shmem/project marker.
	if _, err := projects.EnsureDefaultProject(); err != nil {
		return fmt.Errorf("ensure default project: %w", err)
	}

	if err := writeCallerIdentityToEnv(); err != nil {
		return err
	}

	if _, err := ensureProviderConfigured(bufio.NewReader(os.Stdin)); err != nil {
		return err
	}

	claudeDir := filepath.Join(homeDir, ".claude")
	if err := os.MkdirAll(claudeDir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", claudeDir, err)
	}

	settingsPath := filepath.Join(claudeDir, "settings.json")
	existingSettings, err := loadExistingSettings(settingsPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem init.", settingsPath, err)
	}
	mergedSettings := mergeHooksIntoSettings(existingSettings, shmemCmd, "claude-code")
	settingsData, _ := json.MarshalIndent(mergedSettings, "", "  ")
	if err := os.WriteFile(settingsPath, append(settingsData, '\n'), 0600); err != nil {
		return fmt.Errorf("write %s: %w", settingsPath, err)
	}
	fmt.Printf("  wrote %s\n", settingsPath)

	claudeMDPath := filepath.Join(claudeDir, "CLAUDE.md")
	if err := appendClaudeMDSnippetStr(claudeMDPath, claudeMDSnippetCLI); err != nil {
		return err
	}

	fmt.Println()
	fmt.Println("Done! Start a new Claude Code or Cowork session to activate.")
	fmt.Println()
	fmt.Println("Every session will now auto-save memories. Routing is per-directory:")
	fmt.Println("  - recommended: run `shmem init` in each repo you work in. Projects are")
	fmt.Println("    shmem's unit of organization and sharing, and they line up with how")
	fmt.Println("    other agent tools already scope work to a directory.")
	fmt.Println("  - sessions anywhere else land in the `default` project")
	fmt.Println()
	fmt.Println("Import your existing history — shmem is more useful the more of your past")
	fmt.Println("work it can see, and imports are additive, so you can add more later.")

	probes := probeImportSources()
	printImportOffer(os.Stdout, probes)
	maybeRunImports(os.Stdin, os.Stdout, probes)

	fmt.Println()
	fmt.Println("Verify it's working after a conversation:")
	fmt.Printf("  %s admin status\n", shmemCmd)
	fmt.Printf("  %s ask \"what was the last thing we discussed?\"\n", shmemCmd)

	return nil
}

// writeMCPJSON wires .mcp.json. Provider configuration (prompt + .env
// write) is handled by ensureProviderConfigured before this is called
// from runInit; we just need the resolved provider/model/baseURL to
// populate the mcp server entry's env block. Pre-v0.2.3 this function
// owned the only provider prompt in the codebase, which is why every
// non-MCP `shmem init` left users unconfigured (issue #130).
func writeMCPJSON(cwd string, shmemMCP, projectName string, cfg providerCfg) error {
	// Create per-project memory
	if _, err := projects.CreateProject(projectName, "Memory for "+filepath.Base(cwd)); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return fmt.Errorf("create project %q: %w", projectName, err)
		}
		fmt.Printf("  project %q already exists — reusing\n", projectName)
	} else {
		fmt.Printf("  created memory project %q\n", projectName)
	}

	// SHMEM_CALLER_USER is deliberately absent: .mcp.json is a project file
	// that gets committed, and a hardcoded user@host there would override
	// every collaborator's own identity (the env block wins over
	// ~/.shmem/.env, which LoadShmemEnv won't clobber). runInit already
	// called writeCallerIdentityToEnv, so each machine supplies its own.
	env := map[string]string{
		"SHMEM_PROJECT":      projectName,
		"SHMEM_CALLER_AGENT": "claude-code",
	}
	if cfg.Provider != "" {
		env["SHMEM_QA_PROVIDER"] = cfg.Provider
	}
	if cfg.Model != "" {
		env["SHMEM_QA_MODEL"] = cfg.Model
	}
	if cfg.BaseURL != "" {
		env["SHMEM_OPENAI_BASE_URL"] = cfg.BaseURL
	}

	shmemEntry := map[string]any{
		"command": shmemMCP,
		"env":     env,
	}

	mcpPath := filepath.Join(cwd, ".mcp.json")

	// Merge shmem entry into existing .mcp.json rather than overwriting, so
	// other MCP servers the user has configured are preserved.
	existing := map[string]any{}
	if raw, err := os.ReadFile(mcpPath); err == nil {
		_ = json.Unmarshal(raw, &existing)
	}
	servers, _ := existing["mcpServers"].(map[string]any)
	if servers == nil {
		servers = map[string]any{}
	}
	servers["shmem"] = shmemEntry
	existing["mcpServers"] = servers

	data, _ := json.MarshalIndent(existing, "", "  ")
	if err := os.WriteFile(mcpPath, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write .mcp.json: %w", err)
	}
	fmt.Printf("  wrote .mcp.json (provider=%s; caller identity comes from %s)\n",
		cfg.Provider, config.EnvFilePath())
	return nil
}

// ensureProviderConfigured makes sure ~/.shmem/.env has a QA provider
// (and key if needed) wired up before init exits (issue #130). The
// detection order, in priority:
//
//  1. SHMEM_QA_PROVIDER already set in env / .env → log and skip.
//     Re-running init shouldn't clobber an existing configuration.
//
//  2. Provider API key already in env (ANTHROPIC_API_KEY,
//     OPENAI_API_KEY, GEMINI_API_KEY, OPENROUTER_API_KEY) → auto-detect
//     the matching provider, write it to .env. The user already
//     supplied the key out-of-band; respect that.
//
//  3. Local Ollama daemon reachable at the configured URL → write
//     SHMEM_QA_PROVIDER=ollama with the default model. No prompt
//     because the daemon is already running — picking it is the
//     lowest-risk default, and the runtime already falls back to ollama
//     when nothing else is set.
//
//  4. Interactive with no provider AND Ollama not installed → prompt to
//     install Ollama (Y/n). On consent, run brew/curl install, start the
//     daemon, pull the default model, and configure provider=ollama.
//     This is the "first 5 minutes" polish path — a user with no key gets
//     a working local LLM with one keystroke.
//
//  5. Interactive with no provider AND Ollama installed but not running →
//     fall through to the legacy multi-provider prompt (anthropic /
//     openai / gemini / ollama / mock). The user has explicitly chosen
//     to be in front of the terminal; let them pick.
//
//  6. Non-interactive with no provider → print the structured
//     PROVIDER_REQUIRED block to STDOUT (not stderr — agents grep stdout
//     for the delimited block and relay it verbatim to their user).
//     Don't fail; capture is still useful without LLM.
//
// Pre-v0.2.3 only writeMCPJSON had the prompt — meaning every default
// `shmem init` left users with no provider configured. Most fell
// through to ollama qwen2.5:1.5b at runtime via auto-detect (when an
// API key happened to be in shell env); users without keys hit "Try:
// ollama serve" errors. The new detection order (3-6 above) closes
// that gap for both human users (steps 4-5) and AI-agent installers
// (step 6 — the PROVIDER_REQUIRED block contract).
// providerCfg is the shape returned by ensureProviderConfigured —
// callers (writeMCPJSON, etc.) need these values to populate downstream
// configs like .mcp.json env blocks.
type providerCfg struct {
	Provider string
	Model    string
	BaseURL  string // only set when provider is openai-compatible
}

// ensureProviderConfigured is the production entry point. Reads
// interactivity from a real TTY and writes user-facing output to
// os.Stdout / os.Stderr.
func ensureProviderConfigured(reader *bufio.Reader) (providerCfg, error) {
	return ensureProviderConfiguredWith(reader, os.Stdout, os.Stderr, isInteractive())
}

// ensureProviderConfiguredWith is the testable inner implementation.
// Tests inject a *bytes.Buffer for stdout/stderr and pass interactive=false
// explicitly so the function doesn't depend on the test process's real TTY.
func ensureProviderConfiguredWith(reader *bufio.Reader, stdout, stderr io.Writer, interactive bool) (providerCfg, error) {
	// Step 1: SHMEM_QA_PROVIDER already set (env or .env loaded into env).
	if existing := os.Getenv("SHMEM_QA_PROVIDER"); existing != "" {
		fmt.Fprintf(stdout, "  provider already configured: %s — skipping prompt\n", existing)
		return providerCfg{
			Provider: existing,
			Model:    os.Getenv("SHMEM_QA_MODEL"),
			BaseURL:  os.Getenv("SHMEM_OPENAI_BASE_URL"),
		}, nil
	}

	// Step 2: API key already in env → use the matching provider.
	if detected := detectProviderFromKeys(); detected != "" {
		if err := writeProviderEnv(detected); err != nil {
			return providerCfg{}, fmt.Errorf("write SHMEM_QA_PROVIDER: %w", err)
		}
		fmt.Fprintf(stdout, "  detected provider from env: %s → wrote SHMEM_QA_PROVIDER=%s\n", detected, detected)
		return providerCfg{
			Provider: detected,
			Model:    os.Getenv("SHMEM_QA_MODEL"),
			BaseURL:  os.Getenv("SHMEM_OPENAI_BASE_URL"),
		}, nil
	}

	// Step 3: Local Ollama daemon already running → silent auto-pick.
	// Only fires when the binary is on PATH AND the HTTP probe returns
	// 2xx in under 1s. Both checks live in detectOllamaRunning.
	if detectOllamaRunning() {
		if err := writeProviderEnv("ollama"); err != nil {
			return providerCfg{}, fmt.Errorf("write SHMEM_QA_PROVIDER: %w", err)
		}
		if err := writeEnvFile("SHMEM_QA_MODEL", llm.DefaultOllamaModel); err != nil {
			return providerCfg{}, fmt.Errorf("write SHMEM_QA_MODEL: %w", err)
		}
		fmt.Fprintf(stdout, "  detected running Ollama daemon → wrote SHMEM_QA_PROVIDER=ollama (model=%s)\n", llm.DefaultOllamaModel)
		return providerCfg{
			Provider: "ollama",
			Model:    llm.DefaultOllamaModel,
		}, nil
	}

	// Non-interactive with no provider AND no daemon: print the
	// structured PROVIDER_REQUIRED block to stdout so an AI agent
	// running `shmem install --auto` on a fresh box can relay it
	// verbatim to its user. We don't return an error — capture is still
	// valuable without LLM, and the install should report success.
	if !interactive {
		printProviderRequiredBlock(stdout)
		// Brief stderr nudge too, in case the agent only logs stderr.
		fmt.Fprintln(stderr, "  warning: no LLM provider configured — see PROVIDER_REQUIRED block above for next steps")
		return providerCfg{}, nil
	}

	// Interactive with nothing configured: present the provider chooser
	// directly. It defaults to a cloud key (the fastest path to a first
	// answer for someone who already has one) and lists Ollama as a
	// deliberate option. We do NOT lead with an Ollama install — a multi-GB
	// local-model download is not something to push in front of the wow
	// moment; it's the choice for users who specifically want a local model.
	// Picking Ollama in the chooser triggers the install from there.
	return promptProviderInteractive(reader)
}

// offerOllamaInstall is the interactive "would you like a free local
// LLM" path. Returns (cfg, true, nil) when the user consented AND the
// install succeeded; (zero, false, nil) when the user declined OR the
// install command isn't available (e.g. Windows) AND we should fall
// through to the legacy prompt; (zero, false, err) on a hard failure.
//
// Doesn't write to .env unless the install succeeded — a half-finished
// install leaves the user no worse off than they were before.
func offerOllamaInstall(reader *bufio.Reader, stdout io.Writer) (providerCfg, bool, error) {
	installCmd := ollamaInstallCmd()
	if installCmd == "" {
		// No install command for this OS — let the legacy prompt handle it.
		return providerCfg{}, false, nil
	}
	fmt.Fprintln(stdout)
	fmt.Fprintln(stdout, "Ollama would give shmem free local memory-query support — runs on your laptop, no API key.")
	fmt.Fprintf(stdout, "Install it now? [Y/n] (will run: %s): ", installCmd)
	answer := strings.ToLower(strings.TrimSpace(readLine(reader)))
	if answer == "n" || answer == "no" {
		fmt.Fprintln(stdout, "  skipped Ollama install — you can pick a different provider below.")
		return providerCfg{}, false, nil
	}

	fmt.Fprintf(stdout, "  running: %s\n", installCmd)
	if err := runShell(installCmd); err != nil {
		fmt.Fprintf(stdout, "  Ollama install failed: %v\n", err)
		fmt.Fprintln(stdout, "  falling back to the provider chooser.")
		return providerCfg{}, false, nil
	}

	// Start the daemon in the background. `ollama serve` is the
	// canonical way; we detach via nohup-style so it survives `shmem`
	// exiting. If serve fails (already running), that's fine — the next
	// probe will succeed.
	fmt.Fprintln(stdout, "  starting Ollama daemon (ollama serve &)")
	_ = startOllamaDaemon()

	// Wait for the daemon to come up, then pull the default model. A fresh
	// `ollama serve` (cold binary, loading runtime) routinely takes longer
	// than a few seconds to accept connections — the old 5s budget tripped
	// users whose daemon was still starting. 30s with 200ms polling returns
	// as soon as it's reachable and only waits the full window on a genuine
	// failure.
	fmt.Fprintln(stdout, "  waiting for Ollama to become reachable (up to 30s)...")
	if !waitForOllama(30 * time.Second) {
		fmt.Fprintln(stdout, "  Ollama didn't become reachable within 30s — falling back to the provider chooser.")
		return providerCfg{}, false, nil
	}
	fmt.Fprintf(stdout, "  pulling default model: ollama pull %s\n", llm.DefaultOllamaModel)
	if err := runShell("ollama pull " + llm.DefaultOllamaModel); err != nil {
		fmt.Fprintf(stdout, "  pull failed: %v — Ollama is installed but model is missing; you can run `ollama pull %s` later.\n", err, llm.DefaultOllamaModel)
	}

	if err := writeProviderEnv("ollama"); err != nil {
		return providerCfg{}, false, fmt.Errorf("write SHMEM_QA_PROVIDER: %w", err)
	}
	if err := writeEnvFile("SHMEM_QA_MODEL", llm.DefaultOllamaModel); err != nil {
		return providerCfg{}, false, fmt.Errorf("write SHMEM_QA_MODEL: %w", err)
	}
	fmt.Fprintf(stdout, "  configured provider=ollama (model=%s)\n", llm.DefaultOllamaModel)
	return providerCfg{Provider: "ollama", Model: llm.DefaultOllamaModel}, true, nil
}

// runShell runs a shell command via `sh -c`. Used for the Ollama install
// path (brew or curl pipe). Inherits stdout/stderr so the user can see
// install progress; returns error on non-zero exit.
func runShell(cmdline string) error {
	cmd := exec.Command("sh", "-c", cmdline)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// startOllamaDaemon spawns `ollama serve` detached so it survives the
// init process exiting. Best-effort: failures are swallowed (the daemon
// may already be running, in which case the subsequent probe will pass).
func startOllamaDaemon() error {
	cmd := exec.Command("ollama", "serve")
	// Detach stdio so the daemon doesn't keep our pipes open.
	cmd.Stdout = nil
	cmd.Stderr = nil
	cmd.Stdin = nil
	return cmd.Start()
}

// waitForOllama polls the daemon URL until it responds 2xx or the
// timeout expires. Returns true on success.
func waitForOllama(timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if ollamaDaemonReachable() {
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

// detectProviderFromKeys mirrors internal/llm/registry.go's detectProvider:
// returns the provider name implied by which API keys are currently
// available, or "" if none. Kept duplicated rather than imported to
// avoid pulling the llm package's other deps into init.go.
func detectProviderFromKeys() string {
	if os.Getenv("SHMEM_ANTHROPIC_KEY") != "" || os.Getenv("ANTHROPIC_API_KEY") != "" {
		return "anthropic"
	}
	if os.Getenv("SHMEM_OPENAI_API_KEY") != "" || os.Getenv("OPENAI_API_KEY") != "" {
		return "openai"
	}
	if os.Getenv("SHMEM_GEMINI_API_KEY") != "" || os.Getenv("GEMINI_API_KEY") != "" {
		return "gemini"
	}
	if os.Getenv("SHMEM_OPENROUTER_API_KEY") != "" || os.Getenv("OPENROUTER_API_KEY") != "" {
		return "openrouter"
	}
	return ""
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

// promptProviderInteractive is the v0.2.3 hoisted version of the prompt
// block that used to live inline in writeMCPJSON. Writes to .env and
// returns the resolved values for downstream config (e.g. .mcp.json).
func promptProviderInteractive(reader *bufio.Reader) (providerCfg, error) {
	fmt.Println()
	fmt.Println("LLM provider for QA synthesis (answering questions about past conversations):")
	fmt.Println("  1. anthropic — Claude API (best quality, requires API key)")
	fmt.Println("  2. openai    — OpenAI API or compatible (Together AI, Groq, Fireworks)")
	fmt.Println("  3. gemini    — Google Gemini API")
	fmt.Println("  4. ollama    — local LLM via Ollama (free, requires ollama)")
	fmt.Println("  5. mock      — keyword-only, no LLM (synthesis disabled)")
	fmt.Print("Choose [1/2/3/4/5] (default: 1): ")
	choice := strings.TrimSpace(readLine(reader))

	provider := "anthropic"
	model := ""
	apiKey := ""
	apiKeyEnvName := ""
	openaiBaseURL := ""

	switch choice {
	case "", "1", "anthropic":
		provider = "anthropic"
		apiKeyEnvName = "ANTHROPIC_API_KEY"
		fmt.Print("Anthropic API key (sk-ant-..., input hidden): ")
		apiKey = strings.TrimSpace(readSecret(reader))
		if apiKey == "" {
			return providerCfg{}, fmt.Errorf("API key required for anthropic provider")
		}
		fmt.Printf("Model (default: %s): ", llm.DefaultAnthropicModel)
		m := strings.TrimSpace(readLine(reader))
		if m != "" {
			model = m
		}
	case "2", "openai":
		provider = "openai"
		apiKeyEnvName = "OPENAI_API_KEY"
		fmt.Print("API key (input hidden): ")
		apiKey = strings.TrimSpace(readSecret(reader))
		if apiKey == "" {
			return providerCfg{}, fmt.Errorf("API key required for openai provider")
		}
		fmt.Print("Base URL (default: https://api.openai.com/v1): ")
		openaiBaseURL = strings.TrimSpace(readLine(reader))
		fmt.Printf("Model (default: %s): ", llm.DefaultOpenAIModel)
		m := strings.TrimSpace(readLine(reader))
		if m != "" {
			model = m
		}
	case "3", "gemini":
		provider = "gemini"
		apiKeyEnvName = "GEMINI_API_KEY"
		fmt.Print("Gemini API key (input hidden): ")
		apiKey = strings.TrimSpace(readSecret(reader))
		if apiKey == "" {
			return providerCfg{}, fmt.Errorf("API key required for gemini provider")
		}
		fmt.Printf("Model (default: %s): ", llm.DefaultGeminiModel)
		m := strings.TrimSpace(readLine(reader))
		if m != "" {
			model = m
		}
	case "4", "ollama":
		provider = "ollama"
		// The user deliberately chose a local model. If Ollama isn't
		// installed, offer to install + serve + pull it now (this is the
		// only place we push the multi-GB download, and only on explicit
		// choice). offerOllamaInstall writes the provider config and pulls
		// the default model itself, so return its result directly.
		if _, err := exec.LookPath("ollama"); err != nil {
			if cfg, ok, err := offerOllamaInstall(reader, os.Stdout); err != nil {
				return providerCfg{}, err
			} else if ok {
				return cfg, nil
			}
			// Declined or install failed — fall through and still record
			// provider=ollama; `shmem status` will warn it's unreachable.
		}
		fmt.Printf("Ollama model (default: %s): ", llm.DefaultOllamaModel)
		m := strings.TrimSpace(readLine(reader))
		if m != "" {
			model = m
		}
	case "5", "mock":
		provider = "mock"
	default:
		return providerCfg{}, fmt.Errorf("unrecognized choice %q (expected 1-5)", choice)
	}

	if err := writeProviderEnv(provider); err != nil {
		return providerCfg{}, err
	}
	if model != "" {
		if err := writeEnvFile("SHMEM_QA_MODEL", model); err != nil {
			return providerCfg{}, err
		}
	}
	if apiKey != "" && apiKeyEnvName != "" {
		if err := writeEnvFile(apiKeyEnvName, apiKey); err != nil {
			return providerCfg{}, err
		}
	}
	if openaiBaseURL != "" {
		if err := writeEnvFile("SHMEM_OPENAI_BASE_URL", openaiBaseURL); err != nil {
			return providerCfg{}, err
		}
	}
	fmt.Printf("  saved provider config to %s\n", config.EnvFilePath())
	return providerCfg{Provider: provider, Model: model, BaseURL: openaiBaseURL}, nil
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
// configured shmem on this machine. Signal: ~/.shmem/.env exists —
// that file is written on every first init (caller identity, provider
// key) and is the cheapest reliable indicator of "this user has used
// shmem before."
//
// Used by initProjectMarker to decide whether to inherit the user's
// existing default project (preferred when they already have facts)
// vs. create a fresh per-cwd project (the legacy default).
func hasExistingShmemConfig() bool {
	home, err := os.UserHomeDir()
	if err != nil {
		return false
	}
	_, err = os.Stat(filepath.Join(home, ".shmem", ".env"))
	return err == nil
}

// initProjectMarker handles the "should this cwd get its own shmem
// project, or inherit the user's default" decision shared by all three
// project-scoped init paths (Claude Code, Codex CLI, Gemini CLI).
//
// Behavior:
//   - isolate=true OR no existing shmem config → create per-cwd project,
//     write .shmem/project marker. (Legacy behavior.)
//   - isolate=false AND existing shmem config → ensure the default
//     project exists, skip writing a marker. cwd will resolve to
//     `default` via projects.GetCurrentProject's walkup-then-default
//     logic, so `shmem ask` queries the user's pre-existing facts
//     instead of an empty store.
//
// Returns the effective project name that will resolve from this cwd.
func initProjectMarker(cwd, projectName string, isolate bool) (string, error) {
	if !isolate && hasExistingShmemConfig() {
		if _, err := projects.EnsureDefaultProject(); err != nil {
			return "", fmt.Errorf("ensure default project: %w", err)
		}
		fmt.Println("  detected existing shmem config — this directory will inherit your default project")
		fmt.Println("    (use --isolate to give this directory its own shmem project instead)")
		return "default", nil
	}
	if _, err := projects.CreateProject(projectName, "Memory for "+filepath.Base(cwd)); err != nil {
		if !strings.Contains(err.Error(), "already exists") {
			return "", fmt.Errorf("create project %q: %w", projectName, err)
		}
	}
	if err := writeShmemProjectFile(cwd, projectName); err != nil {
		return "", err
	}
	return projectName, nil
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
	if err := writeEnvFile("SHMEM_QA_PROVIDER", provider); err != nil {
		return err
	}
	if os.Getenv("SHMEM_LLM_PROVIDER") != "" {
		return nil
	}
	return writeEnvFile("SHMEM_LLM_PROVIDER", provider)
}

// writeEnvFile saves a key=value pair to ~/.shmem/.env.
// Updates existing keys in-place, preserving other content.
func writeEnvFile(envVarName, value string) error {
	envPath := config.EnvFilePath()
	dir := filepath.Dir(envPath)

	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}

	// Read existing file (if any) and update in place
	var lines []string
	found := false

	if data, err := os.ReadFile(envPath); err == nil {
		for _, line := range strings.Split(string(data), "\n") {
			trimmed := strings.TrimSpace(line)
			raw := strings.TrimPrefix(trimmed, "export ")
			if eq := strings.IndexByte(raw, '='); eq >= 0 {
				key := strings.TrimSpace(raw[:eq])
				if key == envVarName {
					lines = append(lines, envVarName+"="+value)
					found = true
					continue
				}
			}
			lines = append(lines, line)
		}
	}

	// Drop trailing empty lines produced by a final newline in the source,
	// so appending a new key doesn't introduce a spurious blank line.
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}

	if !found {
		lines = append(lines, envVarName+"="+value)
	}

	content := strings.Join(lines, "\n")
	if !strings.HasSuffix(content, "\n") {
		content += "\n"
	}

	if err := os.WriteFile(envPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("write %s: %w", envPath, err)
	}
	return nil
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
// To bump version: change the literal in claudeMDSnippet and
// claudeMDSnippetCLI (mode-specific markers, so a bump means editing
// both literals). Build won't catch a mismatch — they're independent
// string constants — so the bump is a coordinated edit.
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

func readLine(reader *bufio.Reader) string {
	line, _ := reader.ReadString('\n')
	return strings.TrimRight(line, "\r\n")
}

// readSecret reads a line like readLine, but without echoing it when
// stdin is a terminal, so a pasted API key doesn't land in the scrollback
// or a screen share. Piped or redirected stdin falls back to readLine.
// It reads the terminal directly only when reader has nothing buffered:
// otherwise the pending bytes would be skipped.
func readSecret(reader *bufio.Reader) string {
	fd := int(os.Stdin.Fd())
	if reader.Buffered() > 0 || !term.IsTerminal(fd) {
		return readLine(reader)
	}
	// ReadPassword restores echo in a defer, which a default-handled
	// Ctrl-C skips; restore it ourselves so the shell isn't left blind.
	if state, err := term.GetState(fd); err == nil {
		sig := make(chan os.Signal, 1)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
		done := make(chan struct{})
		defer func() { signal.Stop(sig); close(done) }()
		go func() {
			select {
			case <-sig:
				_ = term.Restore(fd, state)
				fmt.Println()
				os.Exit(130)
			case <-done:
			}
		}()
	}
	b, err := term.ReadPassword(fd)
	fmt.Println() // the Enter that ended the input wasn't echoed either
	if err != nil {
		return ""
	}
	return string(b)
}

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

**Tool preference.** Always use the ` + "`" + `ask_memory` + "`" + ` and ` + "`" + `recall_memory` + "`" + ` MCP tools
for retrieval — never invoke ` + "`" + `shmem ask` + "`" + ` via Bash. The CLI binary is not
available in sandboxed environments (Cowork, containers, hosted deployments)
and running it via Bash prevents the fact from being properly filtered.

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

const claudeMDSnippetCLI = `## Memory (shmem)
<!-- shmem-memory-snippet: v5-cli -->

This project uses shmem for cross-session memory. Hooks save the conversation
automatically — never call ` + "`" + `shmem add` + "`" + ` unless the user explicitly says "remember this".
When you do write, facts are atomic: one self-contained statement per
` + "`" + `shmem add` + "`" + ` call, carrying its own names and keywords. Retrieval is
keyword-based, so entities buried mid-paragraph in a multi-fact blob become
unfindable — split multi-fact content into separate calls.

### Reading from memory — default-on, not opt-in

**At session start**, before responding to the user's first message, run:
` + "```" + `bash
shmem ask "What was the last thing we worked on in this directory?"
` + "```" + `

Do this every session. The cost of a miss (silently generating an answer that
contradicts memory) is much worse than the cost of a redundant query.

**Trigger phrases.** If the user's message contains any of these, your first
action must be ` + "`" + `shmem ask` + "`" + ` *before* generating a response:
- "where were we", "pick up", "last time", "we discussed", "remember when",
  "per your earlier comment", "as we said"
- A name (person, project, decision, file) you don't have in conversation context
- Historical-state questions ("have we shipped X", "status of Y", "did we decide Z")
- Architectural / design decisions where prior context would matter

**Default to asking when unsure.** The signal to reach for memory is "this
prompt references something not in my visible context," not "the user used a
magic word." If you can't fully ground the answer from what you can see, ask.

` + "```" + `bash
shmem ask "<the question>"        # synthesized answer (preferred for most reads)
shmem query "<keywords>"          # raw timestamped facts; useful with --since 1h, --source user
` + "```" + `

### Sharing with a team (optional, off by default)

Some setups let the user share memories with teammates, through their shmem
server. Sharing is off until the user turns it on for their account
(` + "`" + `shmem share enable` + "`" + `); if it's off, every sharing verb refuses with a clear
error — don't work around it. When it's on, the server's scan proposes
share-worthy moments; relay a shmem share update when it appears and
offer — but never share anything without the user's explicit yes (or a share
rule they set). ` + "`" + `shmem share` + "`" + ` shows what's pending; ` + "`" + `shmem share log` + "`" + ` and
` + "`" + `shmem share show <id>` + "`" + ` inspect what's shared and who can see it;
` + "`" + `shmem share <id>` + "`" + ` shares once the user agrees; ` + "`" + `shmem unshare <id>` + "`" + `
pulls it back.
`
