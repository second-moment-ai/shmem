package cli

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotes"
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
	// Signed in, the list is also what syncs, unless a project on it
	// is marked local-only.
	signedIn := false
	if s, err := remotes.Load(); err == nil {
		_, signedIn = s.DefaultRemote()
	}
	if signedIn {
		lines[0] = fmt.Sprintf("Scoped mode: capturing and syncing only %s.", fmtCount(len(sc.Projects), "project"))
	}
	for _, p := range sc.Projects {
		line := fmt.Sprintf("  %s  %s", p.Name, strings.Join(p.Folders, ", "))
		if signedIn && projects.IsLocalOnly(p.Name) {
			line += "  (local-only: captured, not synced)"
		}
		lines = append(lines, line)
	}
	return lines
}

// accountProjects names the projects the signed-in account holds, nil
// when the server can't be asked (it is unreachable, or predates
// list_project_counts).
func accountProjects() []string {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var remote projectCounts
	if _, ok, err := callRemoteToolStructured(ctx, "list_project_counts", nil, &remote); err != nil || !ok {
		return nil
	}
	var names []string
	for name, n := range remote.Counts {
		if n > 0 && !projects.IsDefault(name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// scopedNothingListedLine is login's download line on a scoped machine
// with no project added: nothing came down, and how to bring one.
func scopedNothingListedLine(onAccount []string) string {
	const how = "Run shmem init in a project's folder to capture it here and download its memory."
	if len(onAccount) == 0 {
		return "  · nothing downloaded: this machine takes only the projects you add. " + how
	}
	return fmt.Sprintf("  · nothing downloaded: this machine takes only the projects you add. Your account has %s. %s",
		strings.Join(onAccount, ", "), how)
}

// syncAddedProject brings a project just added to the scoped-mode list
// in step with the signed-in account: its memory there comes down, and
// what this machine already holds in it goes up. A machine that isn't
// signed in does nothing. Failures are warnings, since the project is
// captured either way and the next pull or push retries.
func syncAddedProject(name string) {
	s, err := remotes.Load()
	if err != nil {
		return
	}
	r, ok := s.DefaultRemote()
	if !ok {
		return
	}
	if projects.IsLocalOnly(name) {
		fmt.Printf("%q is local-only on this machine, so its memory stays here. To sync it: shmem admin project sync %s\n", name, shellQuote(name))
		return
	}
	// Counted before the download, which adds the account's copies.
	counts, cerr := localProjectCounts()
	fmt.Printf("It syncs with your account on %s. Downloading what the account has in it:\n\n", login.HostOf(r.URL))
	if err := runPullAll(r.Name, loginPullTimeout, name); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\nTo retry: shmem pull --project %s\n", err, shellQuote(name))
	}
	if cerr != nil || counts[name] == 0 {
		return
	}
	fmt.Printf("\nUploading what this machine has in it:\n\n")
	if err := runPushAll(r.Name, 100, 4, []string{name}); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %v\nTo retry: shmem push --all --project %s\n", err, shellQuote(name))
	}
}
