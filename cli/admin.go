package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/telemetry"
)

func newAdminCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "admin",
		Short: "Manage shmem configuration and infrastructure",
		Long:  "Administrative commands for managing projects, groups, telemetry, and status.",
	}

	cmd.AddCommand(
		newStatusCmd(),
		newModelsCmd(),
		newEmbedCmd(),
		newIndexBuildCmd(),
		newRankBackfillCmd(),
		newProjectCmd(),
		newGroupCmd(),
		newMigrateOwnerIdentityCmd(),
		newMigrateCmd(),
		newQueueCmd(),
		newSyncStatusCmd(),
		newTelemetryCmd(),
		newConnectAgentsCmd(),
		newScopeCmd(),
	)

	return cmd
}

// telemetryDocsURL is where the full list of what a heartbeat contains
// lives. Printed on opt-in so "on" is an informed yes.
const telemetryDocsURL = "https://shmem.secondmoment.ai/docs/latest/reference/#telemetry"

func newTelemetryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telemetry [on|off]",
		Short: "Turn anonymous usage reporting on or off",
		Long: `Controls anonymous usage reporting, which is OFF unless you turn it on.

When on, shmem sends a daily heartbeat with aggregate metrics (fact count,
active weeks, QA provider) and one-time setup milestones to
shmem.secondmoment.ai. No fact content, queries, or user identity is ever
sent, and there is no third-party analytics vendor in the path.

  shmem admin telemetry        Show current status
  shmem admin telemetry on     Turn usage reporting on
  shmem admin telemetry off    Turn it off, and silence the update check

Turning it OFF also disables the daily update check, on the reading that
someone who says "off" means no network calls at all. To keep the update
check while leaving usage reporting off, just leave this alone — that is
the default. To silence only the update check, set SHMEM_NO_UPDATE_CHECK=1.

You can also set SHMEM_TELEMETRY=on or =off in your environment, which
takes precedence over the persistent setting.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				switch {
				case telemetry.Enabled():
					fmt.Println("Usage reporting: on (anonymous daily heartbeat)")
					fmt.Println("Update check:    on")
					fmt.Println("Run 'shmem admin telemetry off' to turn both off.")
				case telemetry.VersionChecksAllowed():
					fmt.Println("Usage reporting: off (the default — nothing is sent)")
					fmt.Println("Update check:    on (anonymous; no machine ID)")
					fmt.Println("Run 'shmem admin telemetry on' to help us see what to fix.")
				default:
					fmt.Println("Usage reporting: off")
					fmt.Println("Update check:    off")
					fmt.Println("Run 'shmem admin telemetry on' to turn both on.")
				}
				return nil
			}
			switch args[0] {
			case "off":
				if err := telemetry.Disable(); err != nil {
					return err
				}
				fmt.Println("Usage reporting off, and the daily update check with it.")
				fmt.Println("You'll need to watch the releases page for new versions.")
			case "on":
				if err := telemetry.Enable(); err != nil {
					return err
				}
				fmt.Println("Usage reporting on. Thank you — it's how we find out what breaks.")
				fmt.Printf("What gets sent: %s\n", telemetryDocsURL)
			default:
				return fmt.Errorf("expected 'on' or 'off', got %q", args[0])
			}
			return nil
		},
	}
	return cmd
}
