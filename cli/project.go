package cli

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/db"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
)

// Routing across these commands mirrors cli/group.go: when a default
// remote is configured (hostedEnabled), every project operation goes to
// the server via the MCP tool of the matching name. Otherwise we fall
// back to the local code path that reads/writes ~/.shmem.
//
// `project delete` is the exception: it deletes the project's facts
// client-side first (so shared facts are retracted from their spaces),
// then calls the server's delete_project for what remains. Its
// confirmation prompt is client-side either way — the server has no way
// to drive a tty round-trip.

func newProjectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Manage memory projects",
	}

	cmd.AddCommand(
		newProjectListCmd(),
		newProjectCreateCmd(),
		newProjectDeleteCmd(),
		newProjectRenameCmd(),
		newProjectInfoCmd(),
		newProjectShareCmd(),
		newProjectUnshareCmd(),
		newProjectSharedCmd(),
		newProjectSetPrivateCmd(),
		newProjectUnsetPrivateCmd(),
		newProjectUnsyncCmd(),
		newProjectSyncCmd(),
	)

	return cmd
}

// projectListEntry is one row in the unified-memory project listing.
type projectListEntry struct {
	Name        string
	FactCount   int    // from the unified DB (DISTINCT project, COUNT(*))
	Description string // from projects.json registry
	HasLegacy   bool   // a ~/.shmem/projects/<name>/ dir exists (not yet migrated or kept as backup)
}

func newProjectListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List project tags in the unified DB (plus any legacy per-project dirs)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				if ok, err := printSyncedProjects(cmd.Context(), os.Stdout); ok || err != nil {
					return err
				}
				out, err := callRemoteTool(cmd.Context(), "list_projects", nil)
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}

			// 1. Tag → fact-count from the unified DB.
			memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
			if err != nil {
				return fmt.Errorf("open unified db: %w", err)
			}
			defer memDB.Close()
			counts, err := memDB.Store.FactCountsByProject()
			if err != nil {
				return fmt.Errorf("count facts by project: %w", err)
			}

			// 2. Union with the registry so registered-but-empty tags show up.
			//    Also annotate which tags still have a legacy directory present.
			//    Facts in no project are listed as "default", not as a
			//    nameless project.
			entries := make(map[string]*projectListEntry)
			for tag, c := range projects.FoldCounts(counts) {
				entries[tag] = &projectListEntry{Name: tag, FactCount: c}
			}
			registered, _ := projects.ListProjects() // legacy listing (registry + dirs)
			for _, p := range registered {
				e, ok := entries[p.Name]
				if !ok {
					// An empty default bucket isn't listed, whatever
					// dirs exist: no other listing shows it either.
					if projects.IsDefault(p.Name) {
						continue
					}
					e = &projectListEntry{Name: p.Name}
					entries[p.Name] = e
				}
				if e.Description == "" {
					e.Description = p.Description
				}
				e.HasLegacy = true
			}

			if len(entries) == 0 {
				fmt.Println("No projects found.")
				fmt.Println("\nProject tags appear here once facts are written. Try:")
				fmt.Println("  shmem add 'note about this project'")
				return nil
			}

			// 3. Stable sorted output.
			names := make([]string, 0, len(entries))
			for n := range entries {
				names = append(names, n)
			}
			sort.Strings(names)

			current := projects.GetCurrentProject()
			fmt.Println("Projects (unified DB tags):")
			for _, n := range names {
				e := entries[n]
				marker := ""
				if e.Name == current {
					marker = " *"
				}
				legacy := ""
				if e.HasLegacy {
					legacy = "  (legacy dir on disk)"
				}
				desc := ""
				if e.Description != "" {
					desc = "  — " + e.Description
				}
				private := ""
				if projects.IsProjectPrivate(e.Name) {
					private = "  (private)"
				}
				fmt.Printf("  %s  (%d facts)%s%s%s%s\n", e.Name, e.FactCount, desc, private, legacy, marker)
			}
			if current != "" {
				fmt.Println("\n* = current project tag (from cwd / SHMEM_DEFAULT_PROJECT)")
			}
			return nil
		},
	}
}

func newProjectCreateCmd() *cobra.Command {
	var description string

	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Register a project tag (creates a config dir for per-tag .shmemignore)",
		Long: `Registers a project tag in the projects.json registry and creates
` + rootDirLabel("projects", "<name>") + ` as the canonical config directory for that tag
(home of any per-tag .shmemignore rules).

In the unified-memory model the actual fact storage is shared at
` + rootDirLabel("db") + `, so creating a project doesn't allocate a database — it
just declares the tag and prepares the config location. The tag becomes
"real" the first time a fact is written to it (via shmem add, hooks,
or import).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "create_project", map[string]any{
					"name":        args[0],
					"description": description,
				})
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}
			name := args[0]
			path, err := projects.CreateProject(name, description)
			if err != nil {
				return err
			}
			fmt.Printf("Registered project tag '%s'\n", name)
			fmt.Printf("  config dir: %s\n", path)
			fmt.Printf("\nWrites tagged '%s' will land in the unified DB at %s.\n",
				name, projects.GetActiveDBPath())
			fmt.Printf("To stamp this tag automatically when writing from a directory, add a marker file:\n")
			fmt.Printf("  echo '%s' > .shmem/project\n", name)
			return nil
		},
	}

	cmd.Flags().StringVarP(&description, "description", "d", "", "Project description")
	return cmd
}

func newProjectDeleteCmd() *cobra.Command {
	var yes bool

	cmd := &cobra.Command{
		Use:   "delete <name>",
		Short: "Permanently delete every fact tagged with this project from the unified DB",
		Long: `Deletes facts WHERE project = <name> from the unified DB and removes
the project's config dir under ` + rootDirLabel("projects", "<name>") + `. Irreversible.

Each fact is deleted as 'shmem delete' would: a fact in a shared space is
first retracted from every space you can write to, so its readers drop
their copies. In hosted mode the project is also deleted on the server.

Unlike older shmem versions where "delete project" just removed a
directory while leaving data intact in unrelated DBs, this command in
the unified-memory model permanently destroys the data.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			// An empty name is the default project too. Passed on as a
			// filter it would mean every project.
			if projects.IsDefault(name) {
				return fmt.Errorf("cannot delete the default project")
			}

			hosted := hostedEnabled()

			// The project's facts as this machine knows them. In hosted
			// mode the local store mirrors the server root, so these are
			// the facts to retract; the server's delete_project then
			// sweeps up anything not yet pulled, plus the config dir.
			memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
			if err != nil {
				return fmt.Errorf("open unified db: %w", err)
			}
			facts, err := memDB.Store.AllByFilter(store.FactFilter{Project: name})
			memDB.Close()
			if err != nil {
				return fmt.Errorf("list facts: %w", err)
			}

			// Legacy dir presence (informational).
			legacyPath, _ := projects.GetProjectPath(name)
			_, legacyErr := os.Stat(legacyPath)
			hasLegacy := legacyErr == nil

			if !hosted && len(facts) == 0 && !hasLegacy {
				return fmt.Errorf("project tag '%s' not found in unified DB and no legacy dir on disk", name)
			}

			if !yes {
				if hosted {
					fmt.Printf("Delete project '%s' here and on the remote shmem server?\n", name)
				} else {
					fmt.Printf("Delete project '%s'?\n", name)
				}
				fmt.Printf("  facts to delete: %d\n", len(facts))
				if hasLegacy {
					fmt.Printf("  legacy dir to remove: %s\n", legacyPath)
				}
				fmt.Print("\nType the project name to confirm: ")

				scanner := bufio.NewScanner(os.Stdin)
				scanner.Scan()
				answer := strings.TrimSpace(scanner.Text())
				if answer != name {
					fmt.Println("Cancelled.")
					return nil
				}
			}

			// Each fact goes the way a single delete does: retracted from
			// every shared space you can write, so readers drop their
			// copies, then deleted here and on your server root.
			ids := make([]string, len(facts))
			for i, f := range facts {
				ids[i] = string(f.ID)
			}
			res, err := sharing.NewPublisher().Delete(ids)
			printDeleteResult(os.Stdout, os.Stderr, res)
			if err != nil {
				return fmt.Errorf("delete facts: %w", err)
			}

			if hosted {
				out, err := callRemoteTool(cmd.Context(), "delete_project", map[string]any{"name": name})
				if err != nil {
					return fmt.Errorf("deleted %d facts locally but the remote delete failed: %w", len(res.Deleted), err)
				}
				printIfNonEmpty(out)
			}

			// Remove legacy dir + registry entry. Best-effort; report any failures.
			if hasLegacy {
				if err := projects.DeleteProject(name); err != nil {
					fmt.Fprintf(os.Stderr, "warning: removed %d facts from unified DB but legacy cleanup failed: %v\n", len(res.Deleted), err)
					return err
				}
			}

			fmt.Printf("Deleted project '%s' (%d facts removed from unified DB", name, len(res.Deleted))
			if hasLegacy {
				fmt.Printf(", legacy dir removed")
			}
			fmt.Println(").")
			return nil
		},
	}

	cmd.Flags().BoolVarP(&yes, "yes", "y", false, "Skip confirmation prompt")
	return cmd
}

func newProjectRenameCmd() *cobra.Command {
	var fromTag string
	var toTag string

	cmd := &cobra.Command{
		Use:   "rename --from OLD --to NEW",
		Short: "Rename a project tag — UPDATEs every matching fact in the unified DB",
		Long: `Renames every fact tagged 'OLD' to be tagged 'NEW' in the unified DB.
Useful for consolidating loose tags ('default' → 'work') or fixing
typos that crept in via import routing.

If a legacy directory exists at ` + rootDirLabel("projects", "OLD") + `, it's renamed to
` + rootDirLabel("projects", "NEW") + ` to keep per-tag .shmemignore rules in sync.`,
		RunE: func(cmd *cobra.Command, args []string) error {
			if fromTag == "" || toTag == "" {
				return fmt.Errorf("--from and --to are required")
			}
			if fromTag == toTag {
				return fmt.Errorf("--from and --to must differ")
			}
			if err := projects.ValidateProjectName(toTag); err != nil {
				return fmt.Errorf("invalid --to: %w", err)
			}

			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "rename_project", map[string]any{
					"from": fromTag,
					"to":   toTag,
				})
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}

			memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
			if err != nil {
				return fmt.Errorf("open unified db: %w", err)
			}
			defer memDB.Close()

			rows, err := memDB.RenameProject(fromTag, toTag)
			if err != nil {
				return err
			}
			if rows > 0 {
				if err := memDB.Save(); err != nil {
					return fmt.Errorf("save: %w", err)
				}
			}

			// Best-effort: rename the legacy config directory if it exists.
			oldPath, _ := projects.GetProjectPath(fromTag)
			if _, statErr := os.Stat(oldPath); statErr == nil {
				newPath, _ := projects.GetProjectPath(toTag)
				if _, dstErr := os.Stat(newPath); os.IsNotExist(dstErr) {
					if err := os.Rename(oldPath, newPath); err != nil {
						fmt.Fprintf(os.Stderr, "warning: renamed %d facts but failed to rename %s → %s: %v\n",
							rows, oldPath, newPath, err)
					} else if err := permissions.MoveProjectPermissions(oldPath, newPath); err != nil {
						fmt.Fprintf(os.Stderr, "warning: renamed %d facts but its grants stayed under the old name: %v\n", rows, err)
					}
				}
			}

			fmt.Printf("Renamed %d fact(s): project='%s' → project='%s'\n", rows, fromTag, toTag)
			return nil
		},
	}

	cmd.Flags().StringVar(&fromTag, "from", "", "Existing project tag (required)")
	cmd.Flags().StringVar(&toTag, "to", "", "New project tag (required)")
	return cmd
}

func newProjectInfoCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "info <name>",
		Short: "Show project details (fact count from unified DB, plus registry metadata)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "project_info", map[string]any{"name": args[0]})
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}

			// "" and "default" both name the facts in no project.
			name := projects.DisplayName(args[0])

			// Fact count comes from the unified DB (DISTINCT project,
			// COUNT(*)). The legacy GetProjectInfo's FactCount is from the
			// per-project dir's facts.db, which after migration is empty
			// or absent — would show stale 0 even when the unified DB
			// has thousands of facts tagged with this project.
			memDB, err := db.Open(projects.GetActiveDBPath(), llm.NewMockLLM(), nil)
			if err != nil {
				return fmt.Errorf("open unified db: %w", err)
			}
			defer memDB.Close()
			counts, err := memDB.Store.FactCountsByProject()
			if err != nil {
				return fmt.Errorf("count facts: %w", err)
			}
			// Facts in no project are counted under "default", as every
			// listing counts them.
			factCount := projects.FoldCounts(counts)[name]

			// Registry metadata (description, created_at) and config-dir
			// path still come from the legacy registry. Tag may exist in
			// the unified DB but not in the registry — that's fine.
			info, regErr := projects.GetProjectInfo(name)
			description := ""
			path := ""
			if regErr == nil {
				description = info.Description
				path = info.Path
			} else if factCount == 0 {
				return fmt.Errorf("project '%s' not found in registry or unified DB", name)
			}

			fmt.Printf("Project: %s\n", name)
			fmt.Printf("  facts: %d  (in unified DB at %s)\n", factCount, projects.GetActiveDBPath())
			if path != "" {
				fmt.Printf("  config dir: %s\n", path)
			}
			if description != "" {
				fmt.Printf("  desc:  %s\n", description)
			}
			if projects.IsProjectPrivate(name) {
				fmt.Printf("  private: yes\n")
			} else {
				fmt.Printf("  private: no\n")
			}

			// Show sharing info if a per-project .permissions.json exists.
			if path != "" {
				if pp, err := permissions.LoadProjectPermissions(path); err == nil && pp != nil {
					for _, g := range pp.Grants {
						fmt.Printf("  shared: group=%s perms=%s\n", g.Group, g.Perms)
					}
				}
			}
			return nil
		},
	}
}

func newProjectShareCmd() *cobra.Command {
	var group string
	var perm string

	cmd := &cobra.Command{
		Use:   "share <project>",
		Short: "Share a project with a group",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "share_project", map[string]any{
					"project":    args[0],
					"group":      group,
					"permission": perm,
				})
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				// A bare group name is the account's own group, as the
				// server resolved it. With the account unknown the mirror
				// keeps the name as given: the device stamp is never the
				// account, so it can't name the group's owner.
				projects.MirrorGrant(args[0], permissions.OwnGroup(cachedAccountIdentity(), group), perm, getCallerUser())
				return nil
			}

			user := getCallerUser()
			if user == "" {
				return fmt.Errorf("SHMEM_CALLER_USER must be set")
			}
			root := getShmemRoot()
			projectName := args[0]

			projectPath, err := projects.GetProjectPath(projectName)
			if err != nil {
				return err
			}
			if _, err := os.Stat(projectPath); os.IsNotExist(err) {
				return fmt.Errorf("project '%s' not found", projectName)
			}

			if err := permissions.ShareProject(root, projectPath, user, user, group, perm); err != nil {
				return err
			}
			fmt.Printf("Shared %s with %s (%s)\n", projectName, permissions.OwnGroup(user, group), perm)
			return nil
		},
	}

	cmd.Flags().StringVarP(&group, "group", "g", "", "Group to share with, as owner/name or the bare name of a group you own (required)")
	cmd.Flags().StringVarP(&perm, "permission", "p", "r", "Permission: r (read) or rw (read-write)")
	_ = cmd.MarkFlagRequired("group")
	return cmd
}

func newProjectUnshareCmd() *cobra.Command {
	var group string
	cmd := &cobra.Command{
		Use:   "unshare <project>",
		Short: "Remove group access from a project (all groups, or one with --group)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				rpcArgs := map[string]any{"project": args[0]}
				if group != "" {
					rpcArgs["group"] = group
				}
				out, err := callRemoteTool(cmd.Context(), "unshare_project", rpcArgs)
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				// Keep the local grant mirror in sync — status and the
				// scoping filters read it (project share's hosted path
				// writes it, so unshare must clear it). Honors --group.
				// A bare name may be mirrored resolved or as given (see
				// project share).
				projects.RemoveGrantMirror(args[0], group)
				if full := permissions.OwnGroup(cachedAccountIdentity(), group); full != group {
					projects.RemoveGrantMirror(args[0], full)
				}
				return nil
			}

			user := getCallerUser()
			if user == "" {
				return fmt.Errorf("SHMEM_CALLER_USER must be set")
			}
			projectName := args[0]

			projectPath, err := projects.GetProjectPath(projectName)
			if err != nil {
				return err
			}

			if err := permissions.UnshareProject(projectPath, user, user, group); err != nil {
				return err
			}
			if group != "" {
				fmt.Printf("Removed %s's access to %s\n", permissions.OwnGroup(user, group), projectName)
			} else {
				fmt.Printf("Removed sharing from %s\n", projectName)
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&group, "group", "", "Remove only this group's grant, as owner/name or the bare name of a group you own (default: all groups)")
	return cmd
}

func newProjectSharedCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "shared",
		Short: "List projects shared with you",
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "list_shared_projects", nil)
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}

			user := getCallerUser()
			if user == "" {
				return fmt.Errorf("SHMEM_CALLER_USER must be set")
			}
			root := getShmemRoot()

			// Find all groups the user belongs to.
			owned, member, _, err := permissions.ListGroupsForUser(root, user)
			if err != nil {
				return err
			}
			allGroups := append(owned, member...)
			if len(allGroups) == 0 {
				fmt.Println("No shared projects (not a member of any groups).")
				return nil
			}

			// Scan local projects for sharing info.
			projectsRoot := filepath.Join(root, "projects")
			entries, err := os.ReadDir(projectsRoot)
			if err != nil {
				if os.IsNotExist(err) {
					fmt.Println("No projects found.")
					return nil
				}
				return err
			}

			var found bool
			for _, entry := range entries {
				if !entry.IsDir() {
					continue
				}
				pp, err := permissions.LoadProjectPermissions(filepath.Join(projectsRoot, entry.Name()))
				if err != nil || pp == nil || len(pp.Grants) == 0 {
					continue
				}
				for _, grant := range pp.Grants {
					for _, g := range allGroups {
						if grant.Group == g {
							fmt.Printf("  %s (group=%s, perms=%s)\n", entry.Name(), grant.Group, grant.Perms)
							found = true
						}
					}
				}
			}

			if !found {
				fmt.Println("No shared projects found.")
			}
			return nil
		},
	}
}

func newProjectSetPrivateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set-private <name>",
		Short: "Mark a project private (its facts are excluded from other projects' retrieval)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := projects.SetProjectPrivate(name, true); err != nil {
				return err
			}
			fmt.Printf("Project '%s' is now private.\n", name)
			return nil
		},
	}
}

func newProjectUnsetPrivateCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "unset-private <name>",
		Short: "Clear the private flag from a project",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			name := args[0]
			if err := projects.SetProjectPrivate(name, false); err != nil {
				return err
			}
			fmt.Printf("Project '%s' is no longer private.\n", name)
			return nil
		},
	}
}
