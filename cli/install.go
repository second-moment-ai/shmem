package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/qasetup"
)

// newInstallCmd is the one setup command, for humans and agents alike:
// create the memory store, wire every agent it detects, import their past
// sessions, and find an LLM to answer with. It asks at most two questions,
// only on a terminal (allowing Claude Code's memory tools, and signing in,
// for someone who already uses shmem in the Claude app), so the same run
// works in a terminal, under `curl | sh`, or from an agent following
// llms.txt; and it is idempotent, so re-running it is how a user picks up
// a newly installed agent or a newly added API key.
func newInstallCmd() *cobra.Command {
	var (
		auto     bool
		hostFlag string
		yes      bool
		provider string
		noImport bool
		allowMem string
		status   bool
		scoped   bool
		signIn   bool
	)
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Set up shmem: wire your agents, import their history, pick an LLM",
		Long: `Sets up shmem on this machine in one non-interactive step:

  - creates the memory store (~/.shmem, or $SHMEM_ROOT)
  - wires every agent it detects — Claude Code, Codex CLI, GitHub Copilot
    CLI, Antigravity, OpenCode — with capture hooks and a short note on
    recalling memory; for Muse, which has no hooks, it writes shmem's
    connector and prints a setup block for the Muse agent to create its
    capture job
  - imports those agents' past sessions (Claude Code, Codex, GitHub
    Copilot CLI, Cursor, Cline, OpenCode), printing progress as it goes
  - settles what answers questions, in this order: an LLM you chose
    before; the server you're signed in to, when it answers for its
    accounts, as the hosted service does; an API key in the environment
    (ANTHROPIC_API_KEY, OPENAI_API_KEY, GEMINI_API_KEY,
    OPENROUTER_API_KEY); Claude Code's Bedrock or Vertex settings; a
    signed-in Claude Code or Codex CLI, used headlessly (and said so);
    and, only when none of those exists and this machine doesn't sync
    with a server, a local Ollama with a model pulled (with a warning
    that local answers are slower and weaker)

It is safe to re-run, and asks at most two things, on a terminal and
without --yes (otherwise it says how):

  - whether Claude Code may run shmem's memory tools without review.
    Claude Code's auto mode reviews each tool call and can refuse a
    memory call; a yes adds permissions.allow rules for reading and
    adding memory, never for deleting or sharing it. It is asked once.
    --allow-memory-tools answers yes, and --allow-memory-tools=no
    removes the rules shmem wrote.
  - when you already use shmem in the Claude app and this machine isn't
    signed in, whether to sign it in to the same account.

--login (or SHMEM_LOGIN=1) also signs the machine in to your shmem account,
as shmem login does, once past sessions are imported. The hosted service
then answers your questions, so no LLM or API key is looked for here.

--provider picks what answers questions. An LLM you name is used from then
on, signed in or not; "account" goes back to the server you're signed in
to, and removes the provider and model set in shmem's .env.

--statusline sets Claude Code's status line to "shmem statusline" (this
session's saves and asks) when no other status line is configured; with
one, it prints the setting to add instead. It is off unless you ask, and
later installs keep whichever you chose. shmem statusline off removes it.

On a signed-in machine it turns Claude Code's claude.ai shmem connector
off, since local shmem covers the same account. Claude Code's config directory honors CLAUDE_CONFIG_DIR,
Codex's CODEX_HOME, and OpenCode's XDG_CONFIG_HOME.

  shmem install                       # everything detected
  shmem install --for codex-cli       # wire one agent only
  shmem install --for muse            # from a Muse agent: connector + capture setup
  shmem install --login               # and sign in to your shmem account
  shmem install --provider anthropic  # skip LLM detection
  shmem install --provider account    # let your shmem account answer
  shmem install --allow-memory-tools  # let Claude Code's auto mode run them
  shmem install --statusline          # show memory in Claude Code's status line
  shmem install --scoped              # capture nothing until shmem init

--scoped (or SHMEM_SCOPED=1) installs in scoped mode: it imports nothing,
and the hooks save nothing outside the projects you add with shmem init.
A machine already in scoped mode stays in it on a later install.
shmem admin scope shows and changes the mode.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			_ = auto
			if provider != "auto" && provider != providerAccount && !slices.Contains(llm.KnownProviders(), provider) {
				return fmt.Errorf("unknown provider %q. Choose one of: auto, account, %s", provider, strings.Join(llm.KnownProviders(), ", "))
			}
			switch allowMem {
			case "", "yes", "no":
			default:
				return fmt.Errorf("--allow-memory-tools takes yes or no, not %q", allowMem)
			}
			statusline := ""
			if status {
				statusline = "on"
			}
			return runInstall(installOpts{host: hostFlag, provider: provider, noImport: noImport, noPrompt: yes, allowMemory: allowMem, statusline: statusline, scoped: scoped || envScoped(), login: signIn || envLogin()})
		},
	}

	cmd.Flags().BoolVar(&auto, "auto", false, "Accepted for compatibility; detection is always on")
	_ = cmd.Flags().MarkHidden("auto")
	cmd.Flags().StringVar(&hostFlag, "for", "",
		"Wire only this agent: "+strings.Join(autoInstallableHosts, " | ")+
			" (cursor, cowork, nanoclaw and openclaw need manual wiring — see the install docs)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Never ask; print the sign-in suggestion instead")
	cmd.Flags().StringVar(&provider, "provider", "auto", "What answers questions: auto | account (the server you're signed in to) | anthropic | openai | gemini | openrouter | ollama | claude-cli | codex-cli | mock")
	cmd.Flags().BoolVar(&signIn, "login", false, "Sign this machine in to your shmem account too (or SHMEM_LOGIN=1)")
	cmd.Flags().BoolVar(&noImport, "no-import", false, "Skip importing past agent sessions")
	cmd.Flags().StringVar(&allowMem, "allow-memory-tools", "",
		"Claude Code: allow shmem's memory tools in permissions.allow (yes), or remove the rules shmem wrote (no)")
	cmd.Flags().Lookup("allow-memory-tools").NoOptDefVal = "yes"
	cmd.Flags().BoolVar(&status, "statusline", false,
		"Claude Code: show this session's memory in the status line (off by default)")
	cmd.Flags().BoolVar(&scoped, "scoped", false,
		"Scoped mode: import nothing, and capture only the projects added with shmem init (also SHMEM_SCOPED=1)")
	return cmd
}

// autoInstallableHosts is the set `install --for` can wire unattended. It
// is the single source of truth for the error message below, so the list a
// user is told cannot drift from the list the switch actually handles —
// which is exactly what happened before: the docs advertised eight hosts,
// normalizeHost accepted four, and the dispatch switch handled three.
//
// Gemini CLI is deliberately absent: it is deprecated in favor of
// Antigravity, so it is no longer advertised. normalizeHost and
// installHosts still handle it, so existing setups keep working.
var autoInstallableHosts = []string{"claude-code", "codex-cli", "copilot-cli", "antigravity", "opencode", "muse"}

// manualHosts are recognized hosts that shmem cannot wire unattended —
// either the harness has no public hooks API (cursor) or the config lives
// somewhere only the user can point us at (container-based harnesses).
// They get a route to their docs section rather than a bare rejection,
// because the agent-install guide is written for agents doing setup on a
// user's behalf, and "unknown host" gives an agent nothing to act on.
var manualHosts = map[string]string{
	"cursor":   "cursor",
	"cowork":   "cowork",
	"nanoclaw": "nanoclaw--openclaw--other-self-hosted-agent-harnesses",
	"openclaw": "nanoclaw--openclaw--other-self-hosted-agent-harnesses",
}

// unsupportedHostErr explains what to do next instead of only stating what
// failed. For a host we know but cannot automate, it names the docs anchor
// with the manual wiring steps.
func unsupportedHostErr(host string) error {
	key := strings.ToLower(strings.TrimSpace(host))
	if anchor, ok := manualHosts[key]; ok {
		return fmt.Errorf(
			"host %q needs manual wiring — shmem can't configure it unattended.\n"+
				"Steps: https://shmem.secondmoment.ai/docs/install/#%s\n"+
				"Auto-installable hosts: %s",
			host, anchor, strings.Join(autoInstallableHosts, ", "))
	}
	return fmt.Errorf(
		"host %q is not auto-installable. Supported: %s\n"+
			"For other hosts, see https://shmem.secondmoment.ai/docs/install/",
		host, strings.Join(autoInstallableHosts, ", "))
}

// detectProviderFromEnv picks the QA provider based on what's
// available in the user's environment. The priority order matches the
// detectProviderFromKeys → Ollama-running chain that
// ensureProviderConfigured uses, so the value reported by
// `shmem status --json` matches what install would have written.
//
// Returns "" when nothing usable is found. Callers that need a
// concrete provider name (e.g. status JSON) treat "" as "unconfigured"
// — that's the cue for an AI agent reading status to fall through to
// the PROVIDER_REQUIRED path.
//
// The Ollama check has a 1-second timeout (see detectOllamaRunning) so
// `shmem install --auto` still exits quickly when no daemon is
// running. Pre-v0.2.4 this function returned "mock" as a fallback;
// that masked the "no provider configured" state and was the silent-
// fallback footgun (#130).
func detectProviderFromEnv() string {
	if p := detectProviderFromKeys(); p != "" {
		return p
	}
	if detectOllamaRunning() {
		return "ollama"
	}
	return ""
}

// StatusJSON is the schema the install manifest's Step 0 probe reads.
// Stable contract — additions OK, removals/renames need a coordinated
// manifest revision. Mirrors the human-readable `shmem status` output.
type StatusJSON struct {
	Installed       bool     `json:"installed"`
	Version         string   `json:"version,omitempty"`
	DBPath          string   `json:"db_path"`
	DefaultProject  string   `json:"default_project"`
	FactCount       int      `json:"fact_count"`
	ConfiguredHosts []string `json:"configured_hosts"`
	// AnsweredBy says what answers questions: "local" (QAProvider),
	// "account" (the signed-in server), or "" when nothing can yet.
	AnsweredBy string `json:"answered_by,omitempty"`
	QAProvider string `json:"qa_provider,omitempty"`
	EnvFile    string `json:"env_file,omitempty"`

	// QAModel and QAModelStatus report whether shmem can actually
	// answer, not just whether it's configured. An agent reading this
	// probe needs to distinguish "ready" from "will 404 on every read
	// because the pinned model was retired" — those look identical if
	// you only report provider and key presence.
	//
	// QAModelStatus is one of: ok, dead, unverified, skipped.
	QAModel       string `json:"qa_model,omitempty"`
	QAModelStatus string `json:"qa_model_status,omitempty"`
	QAModelDetail string `json:"qa_model_detail,omitempty"`

	// Account is where this machine stands with a shmem account, from
	// local state: "signed_in", "signed_out" or "not_signed_in".
	// AccountServer and AccountName are set once signed in, and
	// ClaudeApp when a shmem connector is listed in Claude Code (the
	// person has an account, whether or not this machine is in it).
	Account       string `json:"account"`
	AccountServer string `json:"account_server,omitempty"`
	AccountName   string `json:"account_name,omitempty"`
	ClaudeApp     bool   `json:"claude_app,omitempty"`
}

// emitStatusJSON gathers the lightweight install-state probe used by
// the manifest's Step 0. Kept in this file alongside `shmem install`
// because the two are a coordinated pair (the manifest specifies their
// contract together).
func emitStatusJSON(version string, probe bool) error {
	st := StatusJSON{
		Installed:      true,
		Version:        version,
		DBPath:         projects.GetActiveDBPath(),
		DefaultProject: projects.ResolveProjectTag(),
		EnvFile:        config.EnvFilePath(),
	}

	switch qasetup.Who() {
	case qasetup.Account:
		st.AnsweredBy = "account"
	default:
		if st.QAProvider = os.Getenv("SHMEM_QA_PROVIDER"); st.QAProvider == "" {
			st.QAProvider = detectProviderFromEnv()
		}
		if st.QAProvider != "" {
			st.AnsweredBy = "local"
		}
	}
	if st.QAProvider != "" {
		st.QAModel = os.Getenv("SHMEM_QA_MODEL")
		if st.QAModel == "" {
			st.QAModel = os.Getenv("SHMEM_LLM_MODEL")
		}
		if st.QAModel == "" {
			st.QAModel = llm.DefaultModelForRole(st.QAProvider, llm.RoleQA)
		}
		if probe {
			h := checkModelHealth(llm.RoleQA, st.QAProvider, st.QAModel)
			st.QAModelStatus = h.Status
			st.QAModelDetail = h.Summary
		} else {
			st.QAModelStatus = "unverified"
			st.QAModelDetail = "not probed (--no-probe)"
		}
	}

	st.ConfiguredHosts = detectConfiguredHosts()

	acct := account.Load()
	st.Account, st.AccountServer, st.AccountName, st.ClaudeApp = acct.Kind.String(), acct.Server, acct.Account, acct.ClaudeApp

	// Fact count is the cheap probe shmem status uses — open the unified
	// DB read-only and ask. Failures here aren't fatal for the probe;
	// the agent only needs to know shmem is installed and runnable.
	if fc, err := cheapFactCount(); err == nil {
		st.FactCount = fc
	}

	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(st)
}

// detectConfiguredHosts looks for hook config files written by previous
// `shmem install` runs (or by hand). Returns the list of host labels
// the manifest's second-agent flow uses to decide "do I need to wire
// myself in or has someone already done it." Best-effort — false
// negatives are acceptable (user can re-run install harmlessly).
func detectConfiguredHosts() []string {
	var hosts []string
	mark := func(path, label string) {
		if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), "shmem hook") {
			hosts = append(hosts, label)
		}
	}
	if dir := claudeConfigDir(); dir != "" {
		mark(filepath.Join(dir, "settings.json"), "claude-code")
	}
	if dir := geminiConfigDir(); dir != "" {
		mark(filepath.Join(dir, "settings.json"), "gemini-cli")
	}
	if dir, err := codexHomeDir(); err == nil {
		mark(filepath.Join(dir, "hooks.json"), "codex-cli")
	}
	if path := copilotHooksPath(); path != "" {
		mark(path, "copilot-cli")
	}
	if dir := antigravityConfigDir(); dir != "" {
		mark(filepath.Join(dir, "hooks.json"), "antigravity")
	}
	// OpenCode captures through a plugin rather than hooks.
	if dir := openCodeConfigDir(); dir != "" {
		if data, err := os.ReadFile(filepath.Join(dir, "opencode.json")); err == nil && strings.Contains(string(data), "shmem-opencode") {
			hosts = append(hosts, "opencode")
		}
	}
	if museConfigured() {
		hosts = append(hosts, "muse")
	}
	return hosts
}

// cheapFactCount returns the unified DB's fact total. Uses the same
// open-then-Stats path `shmem status` does (mock LLM, read-only intent),
// so the cost is identical (~hundreds of ms on a populated DB). Worth
// it for the install probe — an agent reading "fact_count: 0" knows
// to suggest history import; "fact_count: 12000" knows the user's
// already been using shmem and to skip directly to wiring its own host.
func cheapFactCount() (int, error) {
	dbPath := projects.GetActiveDBPath()
	if _, err := os.Stat(dbPath); err != nil {
		return 0, nil
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return 0, err
	}
	defer memDB.Close()
	stats, err := memDB.Stats()
	if err != nil {
		return 0, err
	}
	return stats.FactCount, nil
}
