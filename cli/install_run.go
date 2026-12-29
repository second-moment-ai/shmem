package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	"github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

type installOpts struct {
	host     string // "" = every detected agent
	provider string // "" or "auto" = detect
	noImport bool
	noPrompt bool // --yes: print the suggestions rather than ask

	// scoped is --scoped or SHMEM_SCOPED: put the machine in scoped
	// mode (internal/scope).
	scoped bool

	// login is --login or SHMEM_LOGIN: sign the machine in too.
	login bool

	// allowMemory is --allow-memory-tools: "yes" allows Claude Code's
	// memory tools, "no" removes the rules shmem wrote, "" asks once.
	allowMemory string

	// statusline is "on" for --statusline (set Claude Code's status
	// line), "off" to remove shmem's (what shmem statusline off does), ""
	// for neither.
	statusline string
}

// installHost is one agent `shmem install` knows how to wire.
type installHost struct {
	name    string // canonical, as accepted by --for
	label   string // product name shown to the user
	wiring  string // what install puts in place, for the ✓ line
	present func() bool
	wire    func(shmemCmd, shmemMCP string) error

	// next, when set, prints what's left for the agent to do once
	// install has wired the host (Muse: create its capture job).
	next func(shmemCmd, shmemMCP string)
}

func installHosts() []installHost {
	return []installHost{
		{
			name:   "claude-code",
			label:  "Claude Code",
			wiring: "capture hooks, memory tools (MCP) and a recall note in CLAUDE.md",
			present: func() bool {
				return os.Getenv("CLAUDECODE") == "1" || dirExists(claudeConfigDir()) || onPath("claude")
			},
			wire: wireClaudeCode,
		},
		{
			name:   "codex-cli",
			label:  "Codex",
			wiring: "capture hooks, memory tools (MCP) and a recall note in AGENTS.md",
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
			name:    "copilot-cli",
			label:   "GitHub Copilot CLI",
			wiring:  "capture hooks, memory tools (MCP) and a recall note in copilot-instructions.md",
			present: copilotPresent,
			wire:    wireCopilot,
		},
		{
			name:    "antigravity",
			label:   "Antigravity",
			wiring:  "a capture hook, memory tools (MCP) and a recall note in ~/.gemini/AGENTS.md",
			present: antigravityPresent,
			wire:    wireAntigravity,
		},
		{
			// Deprecated in favor of Antigravity and no longer advertised,
			// but still wired where it is actually installed.
			name:   "gemini-cli",
			label:  "Gemini CLI",
			wiring: "capture hooks, memory tools (MCP) and a recall note in GEMINI.md",
			present: func() bool {
				// Not the ~/.gemini directory alone: Antigravity creates
				// it too, and its users don't have Gemini CLI.
				return onPath("gemini") || fileExistsAt(filepath.Join(geminiConfigDir(), "settings.json"))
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
			wiring: "memory tools (MCP), a capture plugin and a recall note in shmem.md",
			present: func() bool {
				return dirExists(openCodeConfigDir()) || onPath("opencode")
			},
			wire: func(_, shmemMCP string) error {
				return writeOpenCodeMCPConfig(filepath.Join(openCodeConfigDir(), "opencode.json"), shmemMCP, true)
			},
		},
		{
			name:    "muse",
			label:   "Muse",
			wiring:  "the shmem connector and capture state",
			present: musePresent,
			wire:    wireMuse,
			next:    printMuseSetup,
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

	fmt.Printf("Welcome to %s, long-term memory for you and your agents.\n", bold("shmem"))
	fmt.Println()

	// Scoped mode is asked for here, or already this machine's (a
	// later install, or a project list brought from another machine).
	scoped := opts.scoped || scope.Load().Scoped
	// What the person asked for, as later runs should remember it: a
	// scoped install skips this run's import without recording a
	// --no-import nobody gave, so leaving scoped mode brings imports back.
	askedNoImport := opts.noImport
	if scoped {
		if err := scope.Enable(); err != nil {
			return fmt.Errorf("scoped mode: %w", err)
		}
		opts.noImport = true
	}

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
		fmt.Printf("  %s memory at %s\n", markOK(), tildePath(projects.GetShmemRoot()))
	} else {
		fmt.Printf("  %s memory created at %s\n", markOK(), tildePath(projects.GetShmemRoot()))
	}

	// 2. Agents.
	shmemCmd, shmemMCP := resolveBinaryPaths()
	wired := 0
	wiredNames := map[string]bool{}
	failed := map[string]bool{}
	for _, h := range hosts {
		present := h.present()
		if opts.host == "" && !present {
			continue
		}
		if err := quietly(func() error { return h.wire(shmemCmd, shmemMCP) }); err != nil {
			fmt.Printf("  %s %s: %v\n", markFail(), bold(h.label), err)
			failed[h.name] = true
			continue
		}
		found := " found"
		if !present {
			found = "" // named with --for before it's installed
		}
		fmt.Printf("  %s %s%s: installed %s\n", markOK(), bold(h.label), found, h.wiring)
		if h.name == "codex-cli" {
			fmt.Println(dim("    Codex asks once to trust shmem's hooks; choose Trust."))
		}
		if h.next != nil {
			h.next(shmemCmd, shmemMCP)
		}
		wired++
		wiredNames[h.name] = true
	}
	if wiredNames["claude-code"] || opts.allowMemory == "no" {
		installMemoryToolsAllow(opts)
	}
	if wiredNames["claude-code"] || opts.statusline != "" {
		installStatusLine(shmemCmd, opts.statusline)
	}
	// Later runs connect agents installed after this one, and retry any
	// that failed here.
	recordPresentAgents(askedNoImport, failed)
	if wired == 0 && len(failed) == 0 {
		fmt.Printf("  %s no supported agents found (Claude Code, Codex, GitHub Copilot CLI, Antigravity, OpenCode, Muse).\n", markNote())
		fmt.Println(dim("    Install one and shmem connects it the next time it runs."))
	} else if wired == 1 && wiredNames["muse"] {
		fmt.Println(dim("    Muse's chat is saved to memory once its agent creates the capture job above."))
	} else if scoped {
		fmt.Println(dim("    Scoped mode: their sessions are saved only in projects you add with shmem init."))
	} else {
		fmt.Println(dim("    From now on, their sessions are saved to memory automatically."))
	}

	// 3. Past sessions.
	imported := 0
	if !opts.noImport {
		imported = runInstallImports()
	}
	factsAfter, _ := cheapFactCount()
	if scoped {
		fmt.Printf("  %s scoped mode: nothing imported. To add a project: %s, in its folder\n", markNote(), cyan("shmem init"))
	}
	if !opts.noImport && imported == 0 && factsAfter == 0 && !opts.login {
		fmt.Printf("  %s no past sessions here. Used shmem elsewhere? %s\n", markNote(), cyan("shmem login"))
	}
	// The one-time index build a store from an older version has left,
	// and whatever a large import left unindexed: started in the
	// background.
	if err := installIndexBuild(opts.noPrompt); err != nil {
		fmt.Printf("  %s index build: %v\n", markFail(), err)
	}

	// 4. The account, when asked for. After the imports, so sign-in can ask
	// which projects sync, and before the LLM, which the account may make
	// unneeded.
	if opts.login {
		installSignIn()
		factsAfter, _ = cheapFactCount()
	}

	// 5. What answers questions.
	haveLLM := installProvider(opts.provider)
	if wiredNames["copilot-cli"] && qasetup.Who() == qasetup.Local {
		if note := copilotKeyNote(); note != "" {
			fmt.Printf("  %s %s\n", markWarn(), note)
		}
	}

	telemetry.Activation(telemetry.MilestoneConfigured)

	var askNote string
	switch {
	case !haveLLM:
		askNote = "works once an LLM is set up (see above)"
	case factsAfter > factsBefore && imported > 0:
		askNote = "it already remembers your imported sessions"
	case factsAfter > 0:
		askNote = "it already remembers your past sessions"
	case scoped:
		askNote = "after your next agent session in a project you added"
	default:
		askNote = "after your next agent session"
	}
	// 6. The account. A signed-in machine keeps Claude Code's claude.ai
	// shmem connector off, since local shmem covers the same account.
	_ = connectorsSync()
	acct := account.Load()

	fmt.Println()
	switch {
	case acct.Kind != account.NotSignedIn:
		fmt.Printf("%s %s\n", bold("Setup is done."), acct.Line(time.Now()))
	case acct.ClaudeApp:
		fmt.Printf("%s Everything is on this machine so far.\n", bold("Setup is done."))
	default:
		fmt.Printf("%s Everything is on this machine; there is no account.\n", bold("Setup is done."))
	}
	fmt.Println()
	fmt.Println("  " + cyan(`shmem ask "what was I working on last week?"`))
	fmt.Println(dim("      " + askNote))
	switch {
	case acct.Kind == account.SignedOut:
		fmt.Println("  " + cyan("shmem login"))
		fmt.Println(dim("      to sign in again, so this memory syncs with your account"))
	case acct.Kind == account.NotSignedIn && acct.ClaudeApp:
		offerClaudeAppSignIn(opts.noPrompt)
	case acct.Kind == account.NotSignedIn:
		fmt.Println("  " + cyan("shmem login"))
		fmt.Println(dim("      to use this memory on your other machines or share it with teammates"))
	}
	return nil
}

// installIndexBuild runs the index build step of install (see
// runIndexBuild); a var so tests skip it.
var installIndexBuild = func(noPrompt bool) error {
	return runIndexBuild(os.Stdout, projects.GetActiveDBPath(), indexBuildOpts{noPrompt: noPrompt, auto: true, indent: "  "})
}

// installConfirmSignIn asks whether to sign this machine in to the
// account the user has through the Claude app; a var so tests can
// answer. Without a terminal there is nobody to ask.
var installConfirmSignIn = confirmSignInOnTerminal

// installLogin signs this machine in, as `shmem login` does; a var so
// tests don't open a browser.
var installLogin = runLogin

// offerClaudeAppSignIn ends install for someone who already uses shmem
// in the Claude app: this machine's memory belongs in that account, so
// install asks to sign in right away, or says how when it can't ask.
func offerClaudeAppSignIn(noPrompt bool) {
	fmt.Println()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if noPrompt || !installConfirmSignIn(ctx) {
		fmt.Println("You use shmem in the Claude app. To sign this machine in to the same account:")
		fmt.Println("  " + cyan("shmem login"))
		return
	}
	if err := installLogin(ctx, loginOptions{}); err != nil {
		fmt.Fprintf(os.Stderr, "Sign-in didn't finish: %v\nMemory stays on this machine for now. To try again: shmem login\n", err)
	}
}

// confirmSignInOnTerminal asks on the terminal, defaulting to yes.
// Without a terminal, or on Ctrl-C, the answer is no.
func confirmSignInOnTerminal(ctx context.Context) bool {
	if !installCanAsk() {
		return false
	}
	fmt.Print("You use shmem in the Claude app. Sign this machine in to the same account? [Y/n]: ")
	// Through inputLines, install's one stdin reader: a second reader
	// would race the one an earlier question started for this line.
	select {
	case <-ctx.Done():
		fmt.Println()
		return false
	case line, ok := <-inputLines():
		if !ok {
			return false // input ended
		}
		a := strings.ToLower(strings.TrimSpace(line))
		return a == "" || strings.HasPrefix(a, "y")
	}
}

// autoImportHints are the importers install runs without asking: agent
// session histories, which are what shmem would have captured had it been
// installed all along. Anything else (a ChatGPT export, GitHub) is an
// explicit choice, so install only points at it.
var autoImportHints = map[string]bool{
	"shmem import --from claude-code": true,
	"shmem import --from cursor":      true,
	"shmem import --from codex-cli":   true,
	"shmem import --from copilot-cli": true,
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
		fmt.Printf("  %s importing past sessions\n", markNote())
		for _, p := range auto {
			count := p.summary
			if n := leadingInt(p.summary); n > 0 {
				count = fmt.Sprint(n)
			}
			if count != "" {
				count = " (" + count + ")"
			}
			fmt.Printf("      %s%s %s ", p.label, count, dim("…"))
			before, _ := cheapFactCount()
			start := time.Now()
			err := quietly(importersByHint[p.hint])
			after, _ := cheapFactCount()
			if err != nil {
				fmt.Printf("%s %v\n", red("failed:"), err)
				continue
			}
			n := after - before
			noun := "memories"
			if n == 1 {
				noun = "memory"
			}
			line := fmt.Sprintf("%d %s", n, noun)
			if d := dimDuration(time.Since(start)); d != "" {
				line += " " + dim(d)
			}
			fmt.Println(line)
			if n > 0 {
				sessions += leadingInt(p.summary)
			}
		}
		if sessions > 0 {
			fmt.Printf("  %s imported %s\n", markOK(), fmtCount(sessions, "past session"))
		}
	}
	for _, p := range manual {
		fmt.Printf("  %s also found %s (%s): %s\n", markNote(), p.label, p.summary, cyan(p.hint))
	}
	return sessions
}

// installProvider settles which LLM answers questions, records it in the
// env file, and prints one line saying so. It reports whether one was found.
func installProvider(explicit string) bool {
	envFile := config.EnvFilePath()
	if explicit == providerAccount {
		return installAccountProvider()
	}
	if explicit != "" && explicit != "auto" {
		if explicit != "mock" {
			if err := writeProviderEnv(explicit); err != nil {
				fmt.Printf("  %s could not save provider: %v\n", markFail(), err)
				return false
			}
		}
		_ = os.Setenv("SHMEM_QA_PROVIDER", explicit)
		if v := qasetup.KeyVar(explicit); v != "" && !llm.HasCredential(explicit) {
			fmt.Printf("  %s answers via %s once %s is set: add it to %s\n", markWarn(), explicit, v, tildePath(envFile))
			return false
		}
		fmt.Printf("  %s answers via %s\n", markOK(), explicit)
		printAgentCLISandboxNote(os.Stdout, explicit, envFile)
		printLocalModelNote(os.Stdout, explicit, envFile)
		return true
	}

	rem, accountAnswers := remotedb.AnsweringRemote()
	if accountAnswers && qasetup.Chosen() == "" {
		printAccountAnswers(rem.URL)
		return true
	}
	if p := os.Getenv("SHMEM_QA_PROVIDER"); p != "" {
		fmt.Printf("  %s answers via %s (already configured)\n", markOK(), qasetup.Label(p))
		if accountAnswers {
			fmt.Println(dim("    Your shmem account can answer instead, with no API key:"))
			fmt.Println("    " + cyan("shmem install --provider account"))
		}
		printAgentCLISandboxNote(os.Stdout, p, envFile)
		printLocalModelNote(os.Stdout, p, envFile)
		return true
	}

	choice := qasetup.Detect()
	if choice.Provider == "" && remotedb.HasDefaultRemote() {
		fmt.Printf("  %s answers through your remote %s\n", markOK(), dim("(no LLM on this machine)"))
		return true
	}
	if choice.Provider == "" {
		fmt.Printf("  %s no LLM found for answering questions\n", markWarn())
		for _, ln := range strings.Split(llm.NoQAProviderHelp(tildePath(envFile)), "\n") {
			if ln == "" {
				fmt.Println()
				continue
			}
			fmt.Println(dim("    " + ln))
		}
		return false
	}
	if err := qasetup.Save(choice); err != nil {
		fmt.Printf("  %s could not save provider: %v\n", markFail(), err)
		return false
	}
	fmt.Printf("  %s answers via %s\n", markOK(), choice.Via)
	if printAgentCLISandboxNote(os.Stdout, choice.Provider, envFile) {
		return true
	}
	if llm.IsAgentCLIProvider(choice.Provider) {
		label := llm.AgentCLILabel(choice.Provider)
		fmt.Println(dim(fmt.Sprintf("    No API key found, so shmem asks %s headlessly. Each answer", label)))
		fmt.Println(dim(fmt.Sprintf("    uses your %s plan and takes a few seconds. For faster", label)))
		fmt.Println(dim(fmt.Sprintf("    answers, add an API key to %s and run", tildePath(envFile))))
		fmt.Printf("    %s %s\n", cyan("shmem install --provider anthropic"), dim("(or openai, gemini)."))
	}
	printLocalModelNote(os.Stdout, choice.Provider, envFile)
	return true
}

// providerAccount is --provider's name for the signed-in server.
const providerAccount = "account"

// installAccountProvider has the server this machine is signed in to answer
// its questions, whatever was set before.
func installAccountProvider() bool {
	rem, inShell, err := qasetup.UseAccount()
	switch {
	case errors.Is(err, qasetup.ErrNotSignedIn):
		fmt.Printf("  %s your account can't answer yet: this machine isn't signed in. Run %s\n", markFail(), cyan("shmem install --login --provider account"))
		return qasetup.Who() != qasetup.Nobody
	case err != nil:
		fmt.Printf("  %s could not switch to your account: %v\n", markFail(), err)
		return false
	case inShell != "":
		fmt.Printf("  %s %s=%s is set in your shell, so that LLM still answers. Unset it, and %s will\n",
			markWarn(), inShell, os.Getenv(inShell), login.HostOf(rem.URL))
		return true
	}
	printAccountAnswers(rem.URL)
	return true
}

func printAccountAnswers(url string) {
	fmt.Printf("  %s %s answers your questions; no API key needed\n", markOK(), login.HostOf(url))
}

// installSignIn signs the machine in to the person's shmem account, unless
// it already is. A sign-in that fails leaves a working local install.
func installSignIn() {
	if account.Load().Kind == account.SignedIn {
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := installLogin(ctx, loginOptions{installing: true}); err != nil {
		fmt.Fprintf(os.Stderr, "Sign-in didn't finish: %v\nMemory stays on this machine for now. To try again: shmem login\n", err)
	}
	fmt.Println()
}

// printAgentCLISandboxNote warns, under the "answers via" line, that an
// agent CLI may not answer from inside a Codex command sandbox that marks
// its network as off, and reports whether it did. The marker is only a
// hint (see llm.AgentCLINetworkMarkedOff), so the note hedges. Its remedy
// replaces the agent-CLI speed note, which would suggest an API key is
// enough.
func printAgentCLISandboxNote(w io.Writer, provider, envFile string) bool {
	if !llm.AgentCLINetworkMarkedOff(provider) {
		return false
	}
	fmt.Fprintf(w, "    %s %s\n", markWarn(), yellow(fmt.Sprintf("%s may not be able to answer inside this Codex sandbox,", llm.AgentCLILabel(provider))))
	fmt.Fprintln(w, yellow("      which marks its network as off (CODEX_SANDBOX_NETWORK_DISABLED=1)."))
	fmt.Fprintln(w, dim("      If an answer fails, run `shmem ask` from a regular terminal,"))
	fmt.Fprintln(w, dim(fmt.Sprintf("      or add an API key to %s and run", tildePath(envFile))))
	fmt.Fprintf(w, "      %s %s\n", cyan("shmem install --provider anthropic"), dim("(or openai, gemini, openrouter)"))
	fmt.Fprintln(w, dim("      somewhere with network access."))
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
	fmt.Fprintf(w, "    %s %s\n", markWarn(), yellow("Local models answer slowly and noticeably worse than cloud"))
	fmt.Fprintln(w, yellow("      models on most laptops.")+dim(" For better answers, add an API key"))
	fmt.Fprintln(w, dim(fmt.Sprintf("      (e.g. ANTHROPIC_API_KEY) to %s and run", tildePath(envFile))))
	fmt.Fprintf(w, "      %s %s\n", cyan("shmem install --provider anthropic"), dim("(or openai, gemini, openrouter)."))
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
