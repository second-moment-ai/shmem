// Package cli implements CLI subcommands for the shmem binary.
package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/indexjob"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/staleservers"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/telemetry"
	"github.com/second-moment-ai/shmem/internal/update"
)

// GlobalFlags holds flags shared by all subcommands.
type GlobalFlags struct {
	Model     string
	OllamaURL string
	Verbose   bool
}

var globalFlags GlobalFlags

// NewRootCmd creates the root cobra command.
func NewRootCmd(version string) *cobra.Command {
	root := &cobra.Command{
		Use:           "shmem",
		Short:         "LLM memory system with multi-index retrieval",
		Long:          "shmem is an external memory system for LLMs with multi-index retrieval.\nSingle-binary distribution for portable, human-readable long-term memory.",
		Version:       version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}

	root.PersistentFlags().StringVar(&globalFlags.Model, "model", "", "LLM model name (default: provider-specific)")
	root.PersistentFlags().StringVar(&globalFlags.OllamaURL, "ollama-url", "", "Ollama server URL (default: http://localhost:11434 or SHMEM_OLLAMA_URL)")
	root.PersistentFlags().BoolVarP(&globalFlags.Verbose, "verbose", "v", false, "Enable verbose output")

	// Polite once-per-day version-check nag. Honors SHMEM_TELEMETRY=off
	// as the master kill switch, plus SHMEM_NO_UPDATE_CHECK=1 as the
	// finer-grained opt-out. Skips non-TTY stderr, dev builds, and
	// setup/hook commands. See internal/update for the full gating
	// matrix.
	root.PersistentPostRun = func(cmd *cobra.Command, args []string) {
		name := cmd.Name()
		if stderrIsNull() {
			// A run nobody reads (Muse's polling hook, a detached fetch)
			// must not use up a notice shown once or once a day. With no
			// name, MaybeNotify checks for a release but shows nothing.
			name = ""
		} else {
			printAccountNotice(cmd)
		}
		update.MaybeNotify(version, os.Stderr, name)
		// The first run after an upgrade (usually a capture hook) restarts
		// Claude Code's shmem servers still on the old binary. Not after
		// `shmem upgrade` itself: this process is the build it replaced,
		// and the new one runs the check (postUpgradeMigrate).
		if cmd.Name() != "upgrade" {
			staleservers.MaybeRestart(version)
		}
	}

	// Core memory operations (top-level)
	root.AddCommand(
		newInitCmd(),
		newInstallCmd(),
		newUpgradeCmd(),
		newAskCmd(),
		newQueryCmd(),
		newAddCmd(),
		newDeleteCmd(),
		newAdminCmd(),
		newImportCmd(),
		newGatewayCmd(),
		newHookCmd(),
		newDocsCmd(),
		newDashboardCmd(),
		newRemoteCmd(),
		newPushCmd(),
		newPullCmd(),
		newIgnoreCmd(),
		newConfigCmd(),
		newShareCmd(),
		newUnshareCmd(),
		newWhoamiCmd(),
		newLoginCmd(),
		newSyncCmd(),
		newLogoutCmd(),
		newStatsCmd(),
		newStatuslineCmd(),
		newTraceCmd(),
	)

	// Hidden aliases for backward compatibility (shmem status, shmem project, etc.)
	for _, mkCmd := range []func() *cobra.Command{newPlainStatusCmd, newProjectCmd, newGroupCmd} {
		alias := mkCmd()
		alias.Hidden = true
		root.AddCommand(alias)
	}

	return root
}

// Execute runs the root command.
func Execute(version, commit string) {
	// Record the running binary's version so commands like
	// `shmem upgrade` can read it without re-threading through every
	// constructor.
	binaryVersion = version
	store.SetBinaryVersion(version)

	// Fire deprecation warning eagerly at startup, BEFORE any command
	// runs. This guarantees the warning lands on stderr cleanly without
	// interleaving with command stdout (which can trip pipe-sensitive
	// usage like `shmem query --ids X | head -1` under SIGPIPE).
	projects.WarnIfShmemProjectDeprecated()

	// The CLI reports its own version on activation events; the MCP
	// server sets this separately in cmd/shmem-mcp.
	telemetry.Version = version

	versionStr := version
	if commit != "" && commit != "none" {
		versionStr = fmt.Sprintf("%s (%s)", version, commit)
	}
	root := NewRootCmd(versionStr)

	// A recall that finds the embedding model missing starts a detached
	// download rather than waiting on it (see SpawnEmbedFetch).
	llm.SetModelFetcher(SpawnEmbedFetch)
	// A write that leaves the ranking index's backlog starts a detached
	// backfill rather than merging it itself (see SpawnRankBackfill).
	store.SetRankBackfillSpawner(SpawnRankBackfill)
	// A background build that finds the store fully indexed removes the
	// nightly job an earlier version installed for it.
	store.SetRankIndexedHook(indexjob.RemoveForFactsDir)

	// Connect any agent installed since setup, so a new Claude Code or
	// Codex captures without the user rerunning install. Before the
	// command runs, so what it reports (status, say) includes the agent.
	if target, _, ferr := root.Find(os.Args[1:]); ferr == nil {
		maybeConnectNewAgents(target)
	}

	_, err := root.ExecuteC()

	// Fire the install milestone after the command runs, on both the
	// success and failure paths. A first-ever invocation that errors
	// out still installed shmem — and is the most interesting case in
	// the funnel, since it's someone who may never come back.
	telemetry.Activation(telemetry.MilestoneInstalled)
	sendHeartbeat()

	if err != nil {
		fmt.Fprintln(os.Stderr, errorText(err))
		os.Exit(1)
	}
}

// plainError is an error whose message is already a complete sentence
// for the user, such as a sign-in the server refused. It prints
// without the "Error:" prefix; the command still exits non-zero.
type plainError struct{ msg string }

func (e *plainError) Error() string { return e.msg }

// errorText is how a command's error prints on stderr.
func errorText(err error) string {
	var p *plainError
	if errors.As(err, &p) {
		return p.msg
	}
	return "Error: " + err.Error() + tlsTrustBlockedHint(err)
}

// sandboxTrustBlocked is the macOS Security framework status a TLS
// handshake reports when the process may not reach the system's
// certificate trust service, as in an agent's sandboxed shell. Go shows
// it as "x509: OSStatus -26276".
const sandboxTrustBlocked = "OSStatus -26276"

// tlsTrustBlockedHint explains an error caused by a sandbox blocking
// certificate verification, which otherwise reads like a bad certificate
// on the server. Empty for any other error.
func tlsTrustBlockedHint(err error) string {
	if !strings.Contains(err.Error(), sandboxTrustBlocked) {
		return ""
	}
	return "\nThis command's sandbox is blocking the certificate check, not the server. " +
		"Allow network access for this command, or use the shmem MCP tools instead of the CLI."
}

// sendHeartbeat reports the daily usage heartbeat from the CLI.
//
// Only shmem-mcp did this before, so an install whose contact with shmem
// is hooks and the CLI reported nothing at all — which is exactly the
// population that breaks quietly, and the one whose reads we need in
// order to measure retention.
//
// Gated on telemetry.Due() so the database is opened only on the one
// invocation per day that will actually send. `shmem hook` runs on every
// agent turn, so that gate is load-bearing, not a micro-optimisation.
func sendHeartbeat() {
	if !telemetry.Due() {
		return
	}
	memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
	if err != nil {
		return
	}
	defer memDB.Close()

	qaProvider, _ := llm.FirstEnv(llm.QAProviderChain...)
	qaModel, _ := llm.FirstEnv(llm.QAModelChain...)
	if latest := telemetry.Heartbeat(projects.GetCurrentProject(), memDB.Store, qaProvider, qaModel); latest != "" {
		// The heartbeat response carries the latest release, so an
		// opted-in machine has already answered today's update check
		// and need not also call GitHub.
		update.RecordCheck(latest)
	}
}
