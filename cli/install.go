package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/config"
	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/telemetry"
)

// newInstallCmd is the agent-facing one-shot bootstrap. Detects the host
// agent and an LLM provider from env, wires hooks accordingly, and exits
// non-interactively. Designed for the install manifest's Step 3 (the
// command an agent runs after fetching the binary).
func newInstallCmd() *cobra.Command {
	var (
		auto     bool
		hostFlag string
		yes      bool
		provider string
	)
	cmd := &cobra.Command{
		Use:   "install",
		Short: "Bootstrap shmem for the calling agent (host + LLM provider auto-detected)",
		Long: `One-shot non-interactive bootstrap for AI agents installing shmem on
behalf of a user. Detects the host agent (Claude Code / Gemini CLI /
Codex CLI / etc.) and an LLM provider from environment markers, writes
the right hooks, and exits cleanly.

Designed for the install manifest's "Step 3: Wire your agent in" — the
single command an agent runs after fetching the binary. Equivalent to:

  shmem install --auto --yes

For explicit control:

  shmem install --for gemini-cli --provider anthropic
  shmem install --for claude-code --provider mock

Host detection (--auto):
  CLAUDECODE / CLAUDE_CODE, or ~/.claude exists  → claude-code (global hooks)
  CODEX_HOME or ~/.codex/sessions exists         → codex-cli
  GEMINI_CLI or ~/.gemini/settings.json exists   → gemini-cli
  (none)                                         → error unless --for is given

Provider detection (--provider auto):
  ANTHROPIC_API_KEY → anthropic
  OPENAI_API_KEY    → openai
  GEMINI_API_KEY    → gemini
  Ollama daemon at localhost:11434 → ollama
  (none)            → prints a structured PROVIDER_REQUIRED block on
                     stdout (see https://shmem.secondmoment.ai/docs/install/)
                     for the agent to relay to its user; capture still works.

This command never prompts the user. If a provider can't be determined
non-interactively, it prints the PROVIDER_REQUIRED block on stdout and
exits 0 — capture (hooks) is still configured, only synthesis is
blocked until the user picks a provider.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			// `shmem install` with no flags is treated as `--auto --yes`,
			// matching the typical agent invocation pattern.
			if !auto && hostFlag == "" {
				auto = true
				yes = true
			}
			if !yes {
				// non-interactive is the *only* mode this command supports;
				// pretending otherwise would just confuse callers. Reject
				// any future `--interactive` request explicitly rather than
				// silently doing the wrong thing.
				yes = true
			}

			host := hostFlag
			if host == "" && auto {
				host = detectHost()
				if host == "" {
					return fmt.Errorf("couldn't determine host agent from environment. Re-run with --for <host> (one of: claude-code, gemini-cli, codex-cli)")
				}
			}

			// Provider configuration is delegated to the per-host wiring
			// below. Each host calls ensureProviderConfigured, which
			// runs the canonical detection order (env var → API keys →
			// running Ollama daemon → fall through). When nothing is
			// available AND we're non-interactive (the agent install
			// path), ensureProviderConfigured prints the structured
			// `=== shmem: PROVIDER_REQUIRED ===` block on STDOUT — a
			// stable contract that AI agents grep for and relay
			// verbatim to their user. See cli/provider_detect.go for
			// the literal delimiters.
			//
			// If --provider was set explicitly (not auto), honor it
			// here so the user's pick wins over auto-detection.
			if provider != "" && provider != "auto" {
				if provider != "mock" {
					if err := writeProviderEnv(provider); err != nil {
						return fmt.Errorf("write provider config: %w", err)
					}
				}
				// Tell downstream ensureProviderConfigured to short-circuit.
				_ = os.Setenv("SHMEM_QA_PROVIDER", provider)
			}

			resolvedProvider := provider
			if resolvedProvider == "" || resolvedProvider == "auto" {
				// Best-effort report only — actual writing happens in
				// ensureProviderConfigured below.
				resolvedProvider = detectProviderFromEnv()
			}

			fmt.Fprintf(os.Stderr, "shmem install: host=%s provider=%s\n", host, resolvedProvider)
			fmt.Fprintln(os.Stderr)

			// Dispatch to the per-host wiring. These functions are
			// already non-interactive on the wiring side (no LLM-
			// provider prompts) — they just write hook configs. Short
			// host aliases ("gemini", "codex", "claude") are mapped to
			// canonical names by normalizeHost (shared with `init --for`).
			normalized, normErr := normalizeHost(host)
			if normErr != nil {
				return unsupportedHostErr(host)
			}
			switch normalized {
			case "claude-code":
				if err := runInitClaudeCodeGlobal(); err != nil {
					return fmt.Errorf("claude-code wiring: %w", err)
				}
			case "gemini-cli":
				if err := runInitGeminiGlobal(); err != nil {
					return fmt.Errorf("gemini-cli wiring: %w", err)
				}
			case "codex-cli":
				if err := runInitCodexGlobal(); err != nil {
					return fmt.Errorf("codex-cli wiring: %w", err)
				}
			case "opencode":
				// runInitOpenCodeGlobal has existed as long as the other
				// three and `init --for opencode` has always used it —
				// install just never dispatched to it, so normalizeHost
				// accepted "opencode" and then this switch rejected it.
				if err := runInitOpenCodeGlobal(); err != nil {
					return fmt.Errorf("opencode wiring: %w", err)
				}
			default:
				return unsupportedHostErr(normalized)
			}

			fmt.Fprintln(os.Stderr)
			fmt.Fprintln(os.Stderr, "Verify with:  shmem status --json")
			// The PROVIDER_REQUIRED block (when no provider could be
			// detected) is printed by ensureProviderConfigured inside
			// the per-host runner above, on STDOUT. Don't duplicate it
			// here — agents grep stdout for the delimited block and
			// would see it twice if we re-printed.
			telemetry.Activation(telemetry.MilestoneConfigured)
			return nil
		},
	}

	cmd.Flags().BoolVar(&auto, "auto", false, "Auto-detect host and provider from environment (default when no other flags are given)")
	cmd.Flags().StringVar(&hostFlag, "for", "",
		"Explicit host: "+strings.Join(autoInstallableHosts, " | ")+
			" (cursor, cowork, nanoclaw and openclaw need manual wiring — see the install docs)")
	cmd.Flags().BoolVar(&yes, "yes", false, "Non-interactive (this command is always non-interactive; flag is accepted for compatibility with documentation)")
	cmd.Flags().StringVar(&provider, "provider", "auto", "LLM provider: auto | anthropic | openai | gemini | ollama | mock")
	return cmd
}

// autoInstallableHosts is the set `install --for` can wire unattended. It
// is the single source of truth for the error message below, so the list a
// user is told cannot drift from the list the switch actually handles —
// which is exactly what happened before: the docs advertised eight hosts,
// normalizeHost accepted four, and the dispatch switch handled three.
var autoInstallableHosts = []string{"claude-code", "gemini-cli", "codex-cli", "opencode"}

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

// detectHost returns the agent type calling shmem install, inferred from
// environment markers, or "" if nothing matches confidently. Order
// reflects observed reliability of each marker — anything with a
// dedicated env var that the harness explicitly sets ranks above
// filesystem signals that may exist for other reasons.
func detectHost() string {
	if os.Getenv("CLAUDECODE") == "1" || os.Getenv("CLAUDE_CODE") != "" {
		return "claude-code"
	}
	if os.Getenv("GEMINI_CLI") != "" {
		return "gemini-cli"
	}
	if os.Getenv("CODEX_HOME") != "" {
		return "codex-cli"
	}
	// Filesystem fallbacks — less reliable (a user could have these
	// directories without actively using the tool) but better than
	// returning "" when the user runs `shmem install --auto` in their own
	// terminal, where the agent's env vars (CLAUDECODE etc.) aren't set.
	// Claude-code is checked first: it's the primary integration, and its
	// env-only detection was the gap that made `install --auto` fail from a
	// user shell.
	if home, err := os.UserHomeDir(); err == nil {
		if _, err := os.Stat(home + "/.claude"); err == nil {
			return "claude-code"
		}
		if _, err := os.Stat(home + "/.codex/sessions"); err == nil {
			return "codex-cli"
		}
		if _, err := os.Stat(home + "/.gemini/settings.json"); err == nil {
			return "gemini-cli"
		}
	}
	return ""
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
	QAProvider      string   `json:"qa_provider,omitempty"`
	EnvFile         string   `json:"env_file,omitempty"`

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

	// CaptureStatus reports whether the write path actually works, which
	// ConfiguredHosts does not: that field only says a hook was written
	// into a config file. A hook registered as a bare `shmem` fails to
	// resolve in the agent's PATH and silently captures nothing, while
	// imported history keeps every read answering normally. An agent
	// reading this probe needs the difference.
	//
	// One of: working, at_risk, unproven, broken, not_configured.
	CaptureStatus string `json:"capture_status,omitempty"`
	CaptureDetail string `json:"capture_detail,omitempty"`
	// LastLiveCapture is RFC 3339, and omitted when nothing has ever been
	// captured live. Imported facts never set it.
	LastLiveCapture string `json:"last_live_capture,omitempty"`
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

	st.QAProvider = os.Getenv("SHMEM_QA_PROVIDER")
	if st.QAProvider == "" {
		st.QAProvider = detectProviderFromEnv()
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

	// Fact count is the cheap probe shmem status uses — open the unified
	// DB read-only and ask. Failures here aren't fatal for the probe;
	// the agent only needs to know shmem is installed and runnable.
	if fc, err := cheapFactCount(); err == nil {
		st.FactCount = fc
	}

	cwd, _ := os.Getwd()
	lastLive, hasLive, _ := lastLiveCapture()
	capture := assessCapture(cwd, lastLive, hasLive)
	st.CaptureStatus = string(capture.State())
	st.CaptureDetail = capture.Summary()
	if hasLive {
		st.LastLiveCapture = lastLive.UTC().Format(time.RFC3339)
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
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	mark := func(path, label string) {
		if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), "shmem hook") {
			hosts = append(hosts, label)
		}
	}
	mark(home+"/.claude/settings.json", "claude-code")
	mark(home+"/.gemini/settings.json", "gemini-cli")
	mark(home+"/.codex/hooks.json", "codex-cli")
	return hosts
}

// cheapFactCount returns the unified DB's fact total. Uses the same
// open-then-Stats path `shmem status` does (mock LLM, read-only intent),
// so the cost is identical (~hundreds of ms on a populated DB). Worth
// it for the install probe — an agent reading "fact_count: 0" knows
// to suggest history import; "fact_count: 12000" knows the user's
// already been using shmem and to skip directly to wiring its own host.
// lastLiveCapture opens the unified DB and asks when something was last
// captured live. Same best-effort contract as cheapFactCount: a probe should
// report what it can rather than fail because the store is absent.
func lastLiveCapture() (time.Time, bool, error) {
	dbPath := projects.GetActiveDBPath()
	if _, err := os.Stat(dbPath); err != nil {
		return time.Time{}, false, nil
	}
	memDB, err := db.Open(dbPath, llm.NewMockLLM(), nil)
	if err != nil {
		return time.Time{}, false, err
	}
	defer memDB.Close()
	return memDB.Store.LastLiveCapture()
}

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
