package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/scope"
)

func newInitCmd() *cobra.Command {
	var forHost string
	var global, noImport bool
	cmd := &cobra.Command{
		Use:   "init [name]",
		Short: "Make this directory a shmem project",
		Long: `Makes the current directory a shmem project: writes .shmem/project, so
memories captured anywhere under it are filed under that project and
reads from here start there. The name defaults to the directory's.
Commit .shmem/project and teammates' sessions in the repo land in the
same project.

That is all init changes in the repo. Capture hooks and the memory
tools are set up once per machine, by ` + "`" + `shmem install` + "`" + `; init runs it
first on a machine where shmem isn't set up yet.

On a machine in scoped mode (shmem install --scoped), init is also what
turns capture on: it adds this folder to the machine's project list, and
nothing is saved from a folder that isn't on it, whether or not the repo
has a .shmem/project.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if global {
				return runInstall(installOpts{host: forHost, noImport: noImport})
			}
			name := ""
			if len(args) == 1 {
				name = args[0]
			}
			return runInitProject(name, installOpts{host: forHost, noImport: noImport})
		},
	}
	cmd.Flags().StringVar(&forHost, "for", "", "")
	cmd.Flags().BoolVar(&global, "global", false, "")
	cmd.Flags().BoolVar(&noImport, "no-import", false, "")
	cmd.Flags().Bool("mcp", false, "")
	cmd.Flags().Bool("isolate", false, "")
	for _, f := range []string{"for", "global", "no-import", "mcp", "isolate"} {
		_ = cmd.Flags().MarkHidden(f)
	}
	return cmd
}

// runInitProject marks cwd as a project, running install first when this
// machine has no user-level shmem setup (or when an agent was named with
// --for).
func runInitProject(name string, install installOpts) error {
	if !machineWired() || install.host != "" {
		if err := runInstall(install); err != nil {
			return err
		}
		fmt.Println()
	}

	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	scoped := scope.Load().Scoped
	if name == "" {
		existing, err := existingMarker(cwd)
		if err != nil {
			return err
		}
		if existing != "" && !scoped {
			fmt.Printf("This directory is already the shmem project %q.\n", existing)
			return nil
		}
		name = existing
	}
	// A name the marker already gives is used as it is: it may be one a
	// teammate committed, and rewriting it would rename their project.
	fromMarker := name != "" && name == readProjectMarker(cwd)
	if name == "" {
		name = filepath.Base(cwd)
		if scoped {
			// The folder listed is the main checkout when cwd is a git
			// worktree, so the name comes from there too, not from the
			// worktree's own directory.
			name = filepath.Base(scope.ProjectFolder(cwd))
		}
	}
	if !fromMarker {
		name = sanitizeProjectName(name)
	}
	if _, err := projects.CreateProject(name, "Memory for "+filepath.Base(cwd)); err != nil && !strings.Contains(err.Error(), "already exists") && !fromMarker {
		return fmt.Errorf("create project %q: %w", name, err)
	}
	if readProjectMarker(cwd) != name {
		if err := writeShmemProjectFile(cwd, name); err != nil {
			return err
		}
	}
	fmt.Println()
	if scoped {
		// The marker only names the project; in scoped mode the list is
		// what turns capture on, so a marker someone else committed
		// still needs this.
		folder := scope.ProjectFolder(cwd)
		added := !scope.Load().Has(name)
		if err := scope.Add(name, folder); err != nil {
			return fmt.Errorf("add %q to the scoped-mode list: %w", name, err)
		}
		fmt.Printf("Sessions under %s are now captured, as project %q.\n", tildePath(folder), name)
		if added {
			// The list also says what syncs, so a project new to it is
			// brought in step with the account now.
			syncAddedProject(name)
		}
		fmt.Printf("To add this project's past sessions: %s\n", cyan("shmem import --dir ."))
		return nil
	}
	fmt.Printf("Sessions under %s are now filed under project %q.\n", tildePath(cwd), name)
	fmt.Println("Commit .shmem/project so teammates' sessions here land in it too.")
	return nil
}

// readProjectMarker returns the project named by cwd/.shmem/project, or "".
func readProjectMarker(cwd string) string {
	data, err := os.ReadFile(filepath.Join(cwd, ".shmem", "project"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// machineWired reports whether shmem's user-level setup has run on this
// machine: install records the agents it saw in agents.json, and earlier
// installs left shmem's hooks in the user-level Claude settings.
// ~/.shmem/.env alone doesn't count. The project-scoped init of earlier
// versions wrote it while leaving hooks only in each repo, so a new repo
// would get no capture.
func machineWired() bool {
	if _, err := os.Stat(agentsSeenPath()); err == nil {
		return true
	}
	dir := claudeConfigDir()
	return dir != "" && len(shmemHookCommandsForEvent(filepath.Join(dir, "settings.json"), "UserPromptSubmit")) > 0
}

// existingMarker is the project cwd's marker names, "" when there is
// none, or an error when a marker is there (perhaps committed by the
// team) but isn't one shmem will use: init without a name must not
// replace it with a guess.
func existingMarker(cwd string) (string, error) {
	name, err := projects.ReadMarker(cwd)
	switch {
	case err == nil:
		return name, nil
	case errors.Is(err, projects.ErrNoMarker):
		return "", nil
	}
	return "", fmt.Errorf("not using this directory's project marker: %v. Fix or remove .shmem/project, or run shmem init <name> to replace it", err)
}
