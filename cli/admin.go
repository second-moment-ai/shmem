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
		newProjectCmd(),
		newGroupCmd(),
		newMigrateOwnerIdentityCmd(),
		newQueueCmd(),
		newSyncStatusCmd(),
		newTelemetryCmd(),
	)

	return cmd
}

func newTelemetryCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "telemetry [on|off]",
		Short: "Enable or disable anonymous usage telemetry",
		Long: `Controls anonymous usage telemetry. shmem sends a daily heartbeat with
aggregate metrics (fact count, active weeks, QA provider) to help improve
the product. No fact content, queries, or user identity is ever sent.

  shmem admin telemetry        Show current status
  shmem admin telemetry off    Disable telemetry
  shmem admin telemetry on     Re-enable telemetry

You can also set SHMEM_TELEMETRY=off in your environment.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				if telemetry.Enabled() {
					fmt.Println("Telemetry: enabled (anonymous daily heartbeat)")
					fmt.Println("Run 'shmem admin telemetry off' to disable.")
				} else {
					fmt.Println("Telemetry: disabled")
					fmt.Println("Run 'shmem admin telemetry on' to re-enable.")
				}
				return nil
			}
			switch args[0] {
			case "off":
				if err := telemetry.Disable(); err != nil {
					return err
				}
				fmt.Println("Telemetry disabled.")
			case "on":
				if err := telemetry.Enable(); err != nil {
					return err
				}
				fmt.Println("Telemetry enabled.")
			default:
				return fmt.Errorf("expected 'on' or 'off', got %q", args[0])
			}
			return nil
		},
	}
	return cmd
}
