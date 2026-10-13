package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

type installOpts struct {
	host     string // "" = every detected agent
	provider string // "" or "auto" = detect
	noImport bool
}

// installHost is one agent `shmem install` knows how to wire.
type installHost struct {
	name    string // canonical, as accepted by --for
	label   string // product name shown to the user
	wiring  string // what wiring it gets, for the ✓ line
	present func() bool
	wire    func(shmemCmd, shmemMCP string) error
}

func installHosts() []installHost {
	return []installHost{
		{
			name:   "claude-code",
			label:  "Claude Code",
			wiring: "capture hooks and a short recall note",
			present: func() bool {
				return os.Getenv("CLAUDECODE") == "1" || dirExists(claudeConfigDir()) || onPath("claude")
			},
			wire: wireClaudeCode,
		},
		{
			name:   "codex-cli",
			label:  "Codex",
			wiring: "capture hooks and a short recall note",
			present: func() bool {
				dir, err := codexHomeDir()
				return (err == nil && dirExists(dir)) || onPath("codex")
			},
			wire: func(shmemCmd, _ string) error {
				if err := writeCodexHooksAndFeature(shmemCmd); err != nil {
					return err
				}
				dir, err := codexHomeDir()
				if err != nil {
					return err
				}
				return appendAgentDocSnippet(filepath.Join(dir, "AGENTS.md"), claudeMDSnippetCLI, "AGENTS.md")
			},
		},
		{
			name:   "gemini-cli",
			label:  "Gemini CLI",
			wiring: "capture hooks and a short recall note",
			present: func() bool {
				return dirExists(geminiConfigDir()) || onPath("gemini")
			},
			wire: func(shmemCmd, _ string) error {
				if err := writeGeminiHooks(shmemCmd); err != nil {
					return err
				}
				return appendAgentDocSnippet(filepath.Join(geminiConfigDir(), "GEMINI.md"), claudeMDSnippetCLI, "GEMINI.md")
			},
		},
		{
			name:   "opencode",
			label:  "OpenCode",
			wiring: "memory tools (MCP) and capture plugin",
			present: func() bool {
				return dirExists(openCodeConfigDir()) || onPath("opencode")
			},
			wire: func(_, shmemMCP string) error {
				return writeOpenCodeMCPConfig(filepath.Join(openCodeConfigDir(), "opencode.json"), shmemMCP, true)
			},
		},
	}
}

// wireClaudeCode merges shmem's hooks into Claude Code's user settings and
// adds the recall note to its user CLAUDE.md.
func wireClaudeCode(shmemCmd, _ string) error {
	dir := claudeConfigDir()
	if dir == "" {
		return fmt.Errorf("resolve Claude Code config dir: no home directory")
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("create %s: %w", dir, err)
	}
	settingsPath := filepath.Join(dir, "settings.json")
	existing, err := loadExistingSettings(settingsPath)
	if err != nil {
		return fmt.Errorf("read %s: %w\n\nRefusing to overwrite a settings.json that can't be parsed; fix or move it and re-run shmem install.", settingsPath, err)
	}
	data, _ := json.MarshalIndent(mergeHooksIntoSettings(existing, shmemCmd, "claude-code"), "", "  ")
	if err := os.WriteFile(settingsPath, append(data, '\n'), 0600); err != nil {
		return fmt.Errorf("write %s: %w", settingsPath, err)
	}
	return appendClaudeMDSnippetStr(filepath.Join(dir, "CLAUDE.md"), claudeMDSnippetCLI)
}

func runInstall(opts installOpts) error {
	hosts := installHosts()
	if opts.host != "" {
		name, err := normalizeHost(opts.host)
		if err != nil {
			return unsupportedHostErr(opts.host)
		}
		var only []installHost
		for _, h := range hosts {
			if h.name == name {
				only = append(only, h)
			}
		}
		if len(only) == 0 {
			return unsupportedHostErr(name)
		}
		hosts = only
	}

	fmt.Println("Welcome to shmem, long-term memory for you")
	fmt.Println("and your agents.")
	fmt.Println()

	// 1. The store.
	// Every earlier install wrote the env file (caller identity), so its
	// presence is what "already set up" means; the DB itself is created
	// lazily, on first capture or import.
	hadStore := hasExistingShmemConfig()
	factsBefore, _ := cheapFactCount()
	if err := quietly(func() error {
		if _, err := projects.EnsureDefaultProject(); err != nil {
			return fmt.Errorf("ensure default project: %w", err)
		}
		ensureGlobalShmemignore()
		return writeCallerIdentityToEnv()
	}); err != nil {
		return err
	}
	if hadStore {
		fmt.Printf("  ✓ memory at %s\n", tildePath(projects.GetShmemRoot()))
	} else {
		fmt.Printf("  ✓ memory created at %s\n", tildePath(projects.GetShmemRoot()))
	}

	// 2. Agents.
	shmemCmd, shmemMCP := resolveBinaryPaths()
	wired := 0
	for _, h := range hosts {
		if opts.host == "" && !h.present() {
			continue
		}
		if err := quietly(func() error { return h.wire(shmemCmd, shmemMCP) }); err != nil {
			fmt.Printf("  ✗ %s: %v\n", h.label, err)
			continue
		}
		fmt.Printf("  ✓ %s detected: %s\n", h.label, h.wiring)
		wired++
	}
	if wired == 0 {
		fmt.Println("  · no supported agents found (Claude Code, Codex, Gemini CLI, OpenCode).")
		fmt.Println("    Install one, then run shmem install again.")
	} else {
		fmt.Println("    (new agent sessions capture automatically)")
	}

	// 3. Past sessions.
	imported := 0
	if !opts.noImport {
		imported = runInstallImports()
	}
	factsAfter, _ := cheapFactCount()
	if imported == 0 && factsAfter == 0 {
		fmt.Println("  · no past sessions here. Used shmem elsewhere? shmem login")
	}

	// 4. An LLM to answer with.
	haveLLM := installProvider(opts.provider)

	telemetry.Activation(telemetry.MilestoneConfigured)

	fmt.Println()
	fmt.Println("Setup is done. Everything is local; there is")
	fmt.Println("no account. From here:")
	fmt.Println()
	fmt.Println(`  shmem ask "what was I working on last week?"`)
	switch {
	case !haveLLM:
		fmt.Println("      works once an LLM is set up (see above)")
	case factsAfter > factsBefore && imported > 0:
		fmt.Println("      it already remembers your imported sessions")
	case factsAfter > 0:
		fmt.Println("      it already remembers your past sessions")
	default:
		fmt.Println("      after your next agent session")
	}
	fmt.Println()
	fmt.Println("  shmem login")
	fmt.Println("      when you want this memory on your other")
	fmt.Println("      machines, or shared with teammates.")
	fmt.Println("      Memories stay local until then")
	return nil
}

// autoImportHints are the importers install runs without asking: agent
// session histories, which are what shmem would have captured had it been
// installed all along. Anything else (a ChatGPT export, GitHub) is an
// explicit choice, so install only points at it.
var autoImportHints = map[string]bool{
	"shmem import --from claude-code": true,
	"shmem import --from cursor":      true,
	"shmem import --from codex-cli":   true,
	"shmem import --from cline":       true,
	"shmem import --from opencode":    true,
}

// runInstallImports imports every detected agent history, one progress line
// per source, and returns how many sessions it found across them. The
// importers' own per-project chatter is suppressed: install reports what it
// pulled in, not how.
func runInstallImports() int {
	probes := probeImportSources()
	var auto, manual []importProbe
	for _, p := range probes {
		if autoImportHints[p.hint] {
			auto = append(auto, p)
		} else {
			manual = append(manual, p)
		}
	}
	sessions := 0
	if len(auto) > 0 {
		fmt.Println("  · importing past sessions")
		for _, p := range auto {
			count := p.summary
			if n := leadingInt(p.summary); n > 0 {
				count = fmt.Sprint(n)
			}
			fmt.Printf("      %s (%s) … ", p.label, count)
			before, _ := cheapFactCount()
			start := time.Now()
			err := quietly(importersByHint[p.hint])
			after, _ := cheapFactCount()
			if err != nil {
				fmt.Printf("failed: %v\n", err)
				continue
			}
			n := after - before
			noun := "memories"
			if n == 1 {
				noun = "memory"
			}
			fmt.Printf("%d %s %s\n", n, noun, dimDuration(time.Since(start)))
			if n > 0 {
				sessions += leadingInt(p.summary)
			}
		}
		if sessions > 0 {
			fmt.Printf("  ✓ imported %s\n", fmtCount(sessions, "past session"))
		}
	}
	for _, p := range manual {
		fmt.Printf("  · also found %s (%s): %s\n", p.label, p.summary, p.hint)
	}
	return sessions
}

// installProvider settles which LLM answers questions, records it in the
// env file, and prints one line saying so. It reports whether one was found.
func installProvider(explicit string) bool {
	envFile := config.EnvFilePath()
	if explicit != "" && explicit != "auto" {
		if explicit != "mock" {
			if err := writeProviderEnv(explicit); err != nil {
				fmt.Printf("  ✗ could not save provider: %v\n", err)
				return false
			}
		}
		_ = os.Setenv("SHMEM_QA_PROVIDER", explicit)
		fmt.Printf("  ✓ answers via %s\n", explicit)
		return true
	}

	if p := os.Getenv("SHMEM_QA_PROVIDER"); p != "" {
		fmt.Printf("  ✓ answers via %s (already configured)\n", providerLabel(p))
		return true
	}

	choice := detectInstallProvider()
	if choice.provider == "" {
		fmt.Println("  ! no LLM found for answering questions")
		for _, ln := range strings.Split(llm.NoQAProviderHelp(tildePath(envFile)), "\n") {
			if ln == "" {
				fmt.Println()
				continue
			}
			fmt.Println("    " + ln)
		}
		return false
	}
	if err := writeProviderEnv(choice.provider); err != nil {
		fmt.Printf("  ✗ could not save provider: %v\n", err)
		return false
	}
	for k, v := range choice.env {
		if err := writeEnvFile(k, v); err != nil {
			fmt.Printf("  ✗ could not save %s: %v\n", k, err)
			return false
		}
	}
	fmt.Printf("  ✓ answers via %s\n", choice.via)
	if llm.IsAgentCLIProvider(choice.provider) {
		label := llm.AgentCLILabel(choice.provider)
		fmt.Printf("    No API key found, so shmem asks %s headlessly. Each\n", label)
		fmt.Printf("    answer uses your %s plan and takes a few seconds. For\n", label)
		fmt.Printf("    faster answers, add an API key to %s and run\n", tildePath(envFile))
		fmt.Println("    shmem install again.")
	}
	return true
}

type providerChoice struct {
	provider string
	via      string            // how it was found, for the ✓ line
	env      map[string]string // extra settings to record alongside it
}

// detectInstallProvider walks the provider chain documented on `shmem
// install`, cheapest and most deliberate signal first. Explicit keys beat
// everything; a signed-in agent CLI is last because it spends the user's
// plan and is the slowest to answer.
func detectInstallProvider() providerChoice {
	keyVars := map[string]string{
		"anthropic":  "ANTHROPIC_API_KEY",
		"openai":     "OPENAI_API_KEY",
		"gemini":     "GEMINI_API_KEY",
		"openrouter": "OPENROUTER_API_KEY",
	}
	if p := detectProviderFromKeys(); p != "" {
		return providerChoice{provider: p, via: fmt.Sprintf("%s (%s)", providerLabel(p), keyVars[p])}
	}

	// Claude Code configured for a cloud provider is a strong, specific
	// signal: the user already has working Claude access there.
	if os.Getenv("CLAUDE_CODE_USE_BEDROCK") == "1" {
		env := map[string]string{}
		if r := firstNonEmptyEnv("AWS_REGION", "AWS_DEFAULT_REGION"); r != "" {
			env["SHMEM_AWS_REGION"] = r
		}
		return providerChoice{provider: "bedrock", via: "Claude on Bedrock (from Claude Code's settings)", env: env}
	}
	if os.Getenv("CLAUDE_CODE_USE_VERTEX") == "1" && os.Getenv("ANTHROPIC_VERTEX_PROJECT_ID") != "" {
		env := map[string]string{
			"SHMEM_VERTEX_PROJECT": os.Getenv("ANTHROPIC_VERTEX_PROJECT_ID"),
			"SHMEM_QA_MODEL":       "claude-haiku-4-5@20251001",
		}
		if r := os.Getenv("CLOUD_ML_REGION"); r != "" {
			env["SHMEM_VERTEX_LOCATION"] = r
		}
		return providerChoice{provider: "vertex", via: "Claude on Vertex AI (from Claude Code's settings)", env: env}
	}

	if models, err := llm.OllamaModels(time.Second); err == nil {
		if m := llm.PickOllamaModel(models); m != "" {
			return providerChoice{provider: "ollama", via: fmt.Sprintf("Ollama (%s)", m), env: map[string]string{"SHMEM_QA_MODEL": m}}
		}
	}

	for _, p := range []string{llm.ProviderClaudeCLI, llm.ProviderCodexCLI} {
		if llm.AgentCLISignedIn(p) {
			return providerChoice{provider: p, via: fmt.Sprintf("your %s sign-in (%s)", llm.AgentCLILabel(p), agentCLICommand(p))}
		}
	}
	return providerChoice{}
}

func agentCLICommand(provider string) string {
	if provider == llm.ProviderCodexCLI {
		return "codex exec"
	}
	return "claude -p"
}

func providerLabel(p string) string {
	switch p {
	case "anthropic":
		return "Anthropic"
	case "openai":
		return "OpenAI"
	case "gemini":
		return "Gemini"
	case "openrouter":
		return "OpenRouter"
	case "ollama":
		return "Ollama"
	case "bedrock":
		return "Bedrock"
	case "vertex":
		return "Vertex AI"
	case llm.ProviderClaudeCLI, llm.ProviderCodexCLI:
		return llm.AgentCLILabel(p) + " (" + agentCLICommand(p) + ")"
	}
	return p
}

// quietly runs fn with stdout and stderr discarded. install reuses the
// wiring and import helpers `shmem init` and `shmem import` share, which
// narrate every file they touch; install summarizes instead.
func quietly(fn func() error) error {
	devnull, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		return fn()
	}
	defer devnull.Close()
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devnull, devnull
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	return fn()
}

func dirExists(path string) bool {
	if path == "" {
		return false
	}
	fi, err := os.Stat(path)
	return err == nil && fi.IsDir()
}

func onPath(bin string) bool {
	_, err := exec.LookPath(bin)
	return err == nil
}

func homePath(elem ...string) string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(append([]string{home}, elem...)...)
}

// tildePath abbreviates the home directory to ~ for display.
func tildePath(p string) string {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == home {
		return "~"
	}
	if strings.HasPrefix(p, home+string(filepath.Separator)) {
		return "~" + p[len(home):]
	}
	return p
}

func firstNonEmptyEnv(names ...string) string {
	for _, n := range names {
		if v := os.Getenv(n); v != "" {
			return v
		}
	}
	return ""
}

// leadingInt parses the count at the start of a probe summary ("214
// sessions"); 0 when there isn't one.
func leadingInt(s string) int {
	n := 0
	for _, r := range s {
		if r < '0' || r > '9' {
			if r == ',' {
				continue
			}
			break
		}
		n = n*10 + int(r-'0')
	}
	return n
}

func dimDuration(d time.Duration) string {
	if d < time.Second {
		return ""
	}
	return "(" + d.Round(time.Second).String() + ")"
}
