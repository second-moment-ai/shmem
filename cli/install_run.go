package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/remotedb"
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
			wiring: "capture hooks, memory tools (MCP) and a short recall note",
			present: func() bool {
				return os.Getenv("CLAUDECODE") == "1" || dirExists(claudeConfigDir()) || onPath("claude")
			},
			wire: wireClaudeCode,
		},
		{
			name:   "codex-cli",
			label:  "Codex",
			wiring: "capture hooks, memory tools (MCP) and a short recall note",
			present: func() bool {
				dir, err := codexHomeDir()
				return (err == nil && dirExists(dir)) || onPath("codex")
			},
			wire: func(shmemCmd, shmemMCP string) error {
				if err := writeCodexHooksAndFeature(shmemCmd); err != nil {
					return err
				}
				if err := wireCodexMCP(shmemMCP); err != nil {
					return err
				}
				dir, err := codexHomeDir()
				if err != nil {
					return err
				}
				return appendAgentDocSnippet(filepath.Join(dir, "AGENTS.md"), claudeMDSnippet, "AGENTS.md")
			},
		},
		{
			name:   "gemini-cli",
			label:  "Gemini CLI",
			wiring: "capture hooks, memory tools (MCP) and a short recall note",
			present: func() bool {
				return dirExists(geminiConfigDir()) || onPath("gemini")
			},
			wire: func(shmemCmd, shmemMCP string) error {
				if err := writeGeminiHooks(shmemCmd); err != nil {
					return err
				}
				if err := wireGeminiMCP(shmemMCP); err != nil {
					return err
				}
				return appendAgentDocSnippet(filepath.Join(geminiConfigDir(), "GEMINI.md"), claudeMDSnippet, "GEMINI.md")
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

// wireClaudeCode merges shmem's hooks into Claude Code's user settings,
// registers the MCP server at user scope, and adds the recall note to its
// user CLAUDE.md.
func wireClaudeCode(shmemCmd, shmemMCP string) error {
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
	if err := wireClaudeCodeMCP(shmemMCP); err != nil {
		return err
	}
	return appendClaudeMDSnippetStr(filepath.Join(dir, "CLAUDE.md"), claudeMDSnippet)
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
	failed := map[string]bool{}
	for _, h := range hosts {
		if opts.host == "" && !h.present() {
			continue
		}
		if err := quietly(func() error { return h.wire(shmemCmd, shmemMCP) }); err != nil {
			fmt.Printf("  ✗ %s: %v\n", h.label, err)
			failed[h.name] = true
			continue
		}
		fmt.Printf("  ✓ %s detected: %s\n", h.label, h.wiring)
		wired++
	}
	// Later runs connect agents installed after this one, and retry any
	// that failed here.
	recordPresentAgents(opts.noImport, failed)
	if wired == 0 && len(failed) == 0 {
		fmt.Println("  · no supported agents found (Claude Code, Codex, Gemini CLI, OpenCode).")
		fmt.Println("    Install one and shmem connects it the next time it runs.")
	} else {
		fmt.Println("    (new agent sessions capture automatically)")
	}

	// 3. Past sessions.
	imported := 0
	if !opts.noImport {
		imported = runInstallImports()
	}
	factsAfter, _ := cheapFactCount()
	if !opts.noImport && imported == 0 && factsAfter == 0 {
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
		if v := qasetup.KeyVar(explicit); v != "" && !llm.HasCredential(explicit) {
			fmt.Printf("  ! answers via %s once %s is set: add it to %s\n", explicit, v, tildePath(envFile))
			return false
		}
		fmt.Printf("  ✓ answers via %s\n", explicit)
		printLocalModelNote(os.Stdout, explicit, envFile)
		return true
	}

	if p := os.Getenv("SHMEM_QA_PROVIDER"); p != "" {
		fmt.Printf("  ✓ answers via %s (already configured)\n", qasetup.Label(p))
		printLocalModelNote(os.Stdout, p, envFile)
		return true
	}

	choice := qasetup.Detect()
	if choice.Provider == "" && remotedb.HasDefaultRemote() {
		fmt.Println("  ✓ answers through your remote (no LLM on this machine)")
		return true
	}
	if choice.Provider == "" {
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
	if err := qasetup.Save(choice); err != nil {
		fmt.Printf("  ✗ could not save provider: %v\n", err)
		return false
	}
	fmt.Printf("  ✓ answers via %s\n", choice.Via)
	if llm.IsAgentCLIProvider(choice.Provider) {
		label := llm.AgentCLILabel(choice.Provider)
		fmt.Printf("    No API key found, so shmem asks %s headlessly. Each\n", label)
		fmt.Printf("    answer uses your %s plan and takes a few seconds. For\n", label)
		fmt.Printf("    faster answers, add an API key to %s and run\n", tildePath(envFile))
		fmt.Println("    shmem install --provider anthropic (or openai, gemini).")
	}
	printLocalModelNote(os.Stdout, choice.Provider, envFile)
	return true
}

// printLocalModelNote warns, under the "answers via" line, that a local
// model answers slowly and worse. Install picks Ollama only when nothing
// else is available, and a user who chose it gets the same note, since
// weak answers are easy to mistake for shmem not working.
func printLocalModelNote(w io.Writer, provider, envFile string) {
	if !strings.EqualFold(provider, "ollama") {
		return
	}
	fmt.Fprintln(w, "    ! Local models answer slowly and noticeably worse than cloud")
	fmt.Fprintln(w, "    models on most laptops. For better answers, add an API key")
	fmt.Fprintf(w, "    (e.g. ANTHROPIC_API_KEY) to %s and run\n", tildePath(envFile))
	fmt.Fprintln(w, "    shmem install --provider anthropic (or openai, gemini, openrouter).")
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
