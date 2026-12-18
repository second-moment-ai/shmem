package cli

import (
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/scope"
)

// captureScope says whether a session in dir is captured. Outside
// scoped mode everything is, and the project is resolved as usual
// (project ""). In scoped mode only a folder on the list is, under the
// project the list names; a session that reports no directory is not.
func captureScope(dir string) (project string, ok bool) {
	sc := scope.Load()
	if !sc.Scoped {
		return "", true
	}
	return sc.Match(dir)
}

// writeScope is captureScope for a command the user runs in the working
// directory, with an error that says what to do.
func writeScope() (project string, err error) {
	sc := scope.Load()
	if !sc.Scoped {
		return "", nil
	}
	if sc.Err != nil {
		return "", fmt.Errorf("shmem is in scoped mode and its project list can't be used: %v", sc.Err)
	}
	cwd, _ := os.Getwd()
	name, ok := sc.Match(cwd)
	if !ok {
		return "", fmt.Errorf("shmem is in scoped mode and this folder isn't in a project on its list. To add it: shmem init")
	}
	return name, nil
}

// envScoped is SHMEM_SCOPED, how the install script asks for scoped
// mode: `curl … | SHMEM_SCOPED=1 sh`.
func envScoped() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SHMEM_SCOPED"))) {
	case "", "0", "false", "no", "off":
		return false
	}
	return true
}

func newScopeCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "scope",
		Short: "Show or change scoped mode",
		Long: `In scoped mode shmem captures and syncs only the projects on this
machine's list. ` + "`shmem init`" + ` adds the project in the current folder.

  shmem admin scope                 # the mode and the list
  shmem admin scope projects        # turn scoped mode on
  shmem admin scope everywhere      # turn it off; the list is kept
  shmem admin scope remove <name>   # take a project off the list`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			printScope(scope.Load())
			return nil
		},
	}
	cmd.AddCommand(
		&cobra.Command{
			Use:   "projects",
			Short: "Capture and sync only the projects on the list",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := scope.Enable(); err != nil {
					return err
				}
				printScope(scope.Load())
				return nil
			},
		},
		&cobra.Command{
			Use:   "everywhere",
			Short: "Capture in every folder, as a default install does",
			Args:  cobra.NoArgs,
			RunE: func(cmd *cobra.Command, args []string) error {
				if err := scope.Disable(); err != nil {
					return err
				}
				printScope(scope.Load())
				return nil
			},
		},
		&cobra.Command{
			Use:   "remove <project>",
			Short: "Take a project off the list",
			Args:  cobra.ExactArgs(1),
			RunE: func(cmd *cobra.Command, args []string) error {
				removed, err := scope.Remove(args[0])
				if err != nil {
					return err
				}
				if !removed {
					return fmt.Errorf("%q is not on the list", args[0])
				}
				fmt.Printf("Removed %q. Its sessions are no longer captured here; memory already saved stays.\n", args[0])
				return nil
			},
		},
	)
	return cmd
}

func printScope(sc scope.State) {
	for _, line := range scopeLines(sc) {
		fmt.Println(line)
	}
}

// scopeLines describes the mode and the list, for `shmem admin scope`
// and status.
func scopeLines(sc scope.State) []string {
	if !sc.Scoped {
		return []string{"Capturing sessions in every folder."}
	}
	if sc.Err != nil {
		return []string{
			"Scoped mode: capturing nothing, because the project list can't be used.",
			"  " + sc.Err.Error(),
			"  To start a new list: shmem init, in a project. To leave scoped mode: shmem admin scope everywhere",
		}
	}
	if len(sc.Projects) == 0 {
		return []string{
			"Scoped mode: capturing nothing yet.",
			"  To capture a project: shmem init, in its folder.",
		}
	}
	lines := []string{fmt.Sprintf("Scoped mode: capturing only %s.", fmtCount(len(sc.Projects), "project"))}
	for _, p := range sc.Projects {
		lines = append(lines, fmt.Sprintf("  %s  %s", p.Name, strings.Join(p.Folders, ", ")))
	}
	return lines
}
