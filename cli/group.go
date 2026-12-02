package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/second-moment-ai/shmem/internal/permissions"
)

// Routing across these commands: when a default remote is configured
// (hostedEnabled), every group operation goes to the server's groups.json
// via the MCP tool of the matching name. Otherwise we fall back to the
// local groups.json under ~/.shmem/.
//
// This split exists because the server doesn't read the client's local
// groups.json — pre-retrofit, `shmem admin group create` on a hosted
// client silently updated only the local file and was useless for the
// multi-machine team product.

func getShmemRoot() string {
	root := os.Getenv("SHMEM_ROOT")
	if root != "" {
		return root
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return home + "/.shmem"
}

func getCallerUser() string {
	return os.Getenv("SHMEM_CALLER_USER")
}

func newGroupCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "group",
		Short: "Manage groups for project sharing",
	}

	cmd.AddCommand(
		newGroupCreateCmd(),
		newGroupDeleteCmd(),
		newGroupInviteCmd(),
		newGroupAcceptCmd(),
		newGroupListCmd(),
		newGroupMembersCmd(),
		newGroupRemoveCmd(),
		newGroupLeaveCmd(),
	)

	return cmd
}

func newGroupCreateCmd() *cobra.Command {
	var org bool
	cmd := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a new group",
		Long:  "Creates <you>/<name>, which you own. With --org, an organization admin creates <org>/<name>\ninstead: the organization owns it and its admins manage it.",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				call := map[string]any{"name": args[0]}
				if org {
					call["org"] = true
				}
				out, err := callRemoteTool(cmd.Context(), "create_group", call)
				if err != nil {
					return err
				}
				printIfNonEmpty(out)
				return nil
			}
			if org {
				return fmt.Errorf("an organization's groups live on a server; sign in first: shmem login")
			}
			user := getCallerUser()
			if user == "" {
				return fmt.Errorf("SHMEM_CALLER_USER must be set")
			}
			root := getShmemRoot()
			if err := permissions.CreateGroup(root, user, args[0]); err != nil {
				return err
			}
			fmt.Printf("Created group %s/%s\n", user, args[0])
			return nil
		},
	}
	cmd.Flags().BoolVar(&org, "org", false, "Create the group as your organization's (admins only)")
	return cmd
}

func newGroupDeleteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <[owner/]name>",
		Short: "Delete a group you own",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "delete_group", map[string]any{"group": args[0]})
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
			if err := permissions.DeleteGroup(root, user, args[0]); err != nil {
				return err
			}
			fmt.Printf("Deleted group %s\n", permissions.OwnGroup(user, args[0]))
			return nil
		},
	}
}

func newGroupInviteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "invite <[owner/]name> <user>",
		Short: "Invite a user to a group you own",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "invite_to_group", map[string]any{
					"group": args[0],
					"user":  args[1],
				})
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
			if err := permissions.InviteToGroup(root, user, args[0], args[1]); err != nil {
				return err
			}
			fmt.Printf("Invited %s to %s\n", args[1], permissions.OwnGroup(user, args[0]))
			return nil
		},
	}
}

func newGroupAcceptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "accept <owner/name>",
		Short: "Accept a pending group invitation",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "accept_invitation", map[string]any{"group": args[0]})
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
			if err := permissions.AcceptInvitation(root, user, args[0]); err != nil {
				return err
			}
			fmt.Printf("Accepted invitation to %s\n", args[0])
			return nil
		},
	}
}

func newGroupListCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List your groups and pending invitations",
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "list_groups", nil)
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
			owned, member, pending, err := permissions.ListGroupsForUser(root, user)
			if err != nil {
				return err
			}
			if len(owned) == 0 && len(member) == 0 && len(pending) == 0 {
				fmt.Println("No groups.")
				return nil
			}
			if len(owned) > 0 {
				fmt.Println("Groups you own:")
				for _, g := range owned {
					fmt.Printf("  %s\n", g)
				}
			}
			if len(member) > 0 {
				fmt.Println("Groups you belong to:")
				for _, g := range member {
					fmt.Printf("  %s\n", g)
				}
			}
			if len(pending) > 0 {
				fmt.Println("Pending invitations:")
				for _, g := range pending {
					fmt.Printf("  %s\n", g)
				}
			}
			return nil
		},
	}
}

func newGroupMembersCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "members <[owner/]name>",
		Short: "Show members of a group",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "members_of_group", map[string]any{"group": args[0]})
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
			members, pending, err := permissions.GetGroupMembers(root, user, args[0])
			if err != nil {
				return err
			}
			fmt.Printf("Group: %s\n", permissions.OwnGroup(user, args[0]))
			fmt.Println("Members:")
			for _, m := range members {
				fmt.Printf("  %s\n", m)
			}
			if len(pending) > 0 {
				fmt.Println("Pending:")
				for _, p := range pending {
					fmt.Printf("  %s\n", p)
				}
			}
			return nil
		},
	}
}

// printIfNonEmpty mirrors the local-path UX: server tools already format
// their own success text (e.g. "Created group alice/foo"), so we just
// pass it through. Skip the println on empty strings so a silent-OK
// tool doesn't add a stray blank line.
func printIfNonEmpty(s string) {
	if s != "" {
		fmt.Println(s)
	}
}

func newGroupRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <[owner/]name> <user>",
		Short: "Remove a member, or withdraw an invitation, from a group you manage",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "remove_from_group", map[string]any{"group": args[0], "user": args[1]})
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
			if err := permissions.RemoveFromGroup(getShmemRoot(), user, args[0], args[1]); err != nil {
				return err
			}
			fmt.Printf("Removed %s from %s\n", args[1], permissions.OwnGroup(user, args[0]))
			return nil
		},
	}
}

func newGroupLeaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "leave <owner/name>",
		Short: "Leave a group, or turn down an invitation to it",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if hostedEnabled() {
				out, err := callRemoteTool(cmd.Context(), "leave_group", map[string]any{"group": args[0]})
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
			if err := permissions.LeaveGroup(getShmemRoot(), user, args[0]); err != nil {
				return err
			}
			fmt.Printf("Left %s\n", args[0])
			return nil
		},
	}
}
