package cli

import (
	"fmt"

	"github.com/spf13/cobra"
)

// Organizations live on the server, so every command here is a call to
// the server this machine is signed in to, through the MCP tool of the
// matching name (see mcpserver/tools_orgs.go).

func newOrgCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "org",
		Short: "See and manage your organization",
		Long: "Every account on a shmem server belongs to one organization: the server's default,\n" +
			"unless you created or joined another. Sharing never crosses an organization.\n\n" +
			"With no subcommand, shows your organization, your role, and invitations waiting for you.",
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "org_status", nil)
		},
	}
	cmd.AddCommand(
		newOrgCreateCmd(),
		newOrgInviteCmd(),
		newOrgUninviteCmd(),
		newOrgAcceptCmd(),
		newOrgDeclineCmd(),
		newOrgRoleCmd(),
		newOrgRemoveCmd(),
		newOrgLeaveCmd(),
		newOrgSetCmd(),
		newOrgProjectCmd(),
	)
	return cmd
}

// orgCall runs an organization tool on the server and prints its answer.
func orgCall(cmd *cobra.Command, tool string, args map[string]any) error {
	out, err := callRemoteTool(cmd.Context(), tool, args)
	if err != nil {
		return err
	}
	printIfNonEmpty(out)
	return nil
}

func newOrgCreateCmd() *cobra.Command {
	var name string
	cmd := &cobra.Command{
		Use:   "create <slug>",
		Short: "Create an organization and become its admin",
		Long: "Creates an organization on a server that allows more than one. The slug prefixes its\n" +
			"projects and groups, as in acme/eng-memory. You leave the organization you were in.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "create_org", map[string]any{"slug": args[0], "name": name})
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Display name (default: the slug)")
	return cmd
}

func newOrgInviteCmd() *cobra.Command {
	var role string
	cmd := &cobra.Command{
		Use:   "invite <email>",
		Short: "Invite someone to your organization (admins)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "invite_to_org", map[string]any{"email": args[0], "role": role})
		},
	}
	cmd.Flags().StringVar(&role, "role", "member", "Role to invite them as: member or admin")
	return cmd
}

func newOrgUninviteCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "uninvite <email>",
		Short: "Withdraw a pending invitation (admins)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "cancel_org_invitation", map[string]any{"email": args[0]})
		},
	}
}

func newOrgAcceptCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "accept <org>",
		Short: "Accept an invitation to an organization",
		Long: "Joins the organization, leaving the one you were in. Your private memory and your own\n" +
			"projects stay with you. You must first leave any group you share with people in the\n" +
			"organization you are leaving.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "accept_org_invitation", map[string]any{"org": args[0]})
		},
	}
}

func newOrgDeclineCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "decline <org>",
		Short: "Turn down an invitation to an organization",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "decline_org_invitation", map[string]any{"org": args[0]})
		},
	}
}

func newOrgRoleCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "role <account> <admin|member>",
		Short: "Change a member's role (admins)",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "set_org_role", map[string]any{"account": args[0], "role": args[1]})
		},
	}
}

func newOrgRemoveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "remove <account>",
		Short: "Remove a member from your organization (admins)",
		Long: "The member loses the organization's projects and groups at once. What they shared\n" +
			"stays in its projects, and their private memory stays theirs.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "remove_org_member", map[string]any{"account": args[0]})
		},
	}
}

func newOrgLeaveCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "leave",
		Short: "Leave your organization for the server's default one",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "leave_org", nil)
		},
	}
}

func newOrgSetCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "set member-create-projects <on|off>",
		Short: "Change an organization setting (admins)",
		Long:  "member-create-projects: whether members who are not admins may create organization projects (default on).",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if args[0] != "member-create-projects" {
				return fmt.Errorf("unknown setting %q (the setting is member-create-projects)", args[0])
			}
			var on bool
			switch args[1] {
			case "on", "true", "yes":
				on = true
			case "off", "false", "no":
			default:
				return fmt.Errorf("%q is not on or off", args[1])
			}
			return orgCall(cmd, "set_org_settings", map[string]any{"member_create_projects": on})
		},
	}
}

func newOrgProjectCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "project",
		Short: "Manage your organization's projects",
		Long: "An organization project is named <org>/<name> and belongs to the organization, so it\n" +
			"outlives any one member's account. Its admins can always read and write it; everyone\n" +
			"else reaches it through a group. Share into it by naming it as a share target.",
	}

	var description, group, permission string
	create := &cobra.Command{
		Use:   "create <name>",
		Short: "Create a project owned by your organization",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "create_org_project", map[string]any{
				"name": args[0], "description": description, "group": group, "permission": permission,
			})
		},
	}
	create.Flags().StringVar(&description, "description", "", "What the project is for")
	create.Flags().StringVar(&group, "group", "", "Group to grant (default for a member: a group of yours named after the project)")
	create.Flags().StringVarP(&permission, "permission", "p", "rw", "That group's access: r or rw")

	var sharePerm string
	share := &cobra.Command{
		Use:   "share <name> <group>",
		Short: "Grant a group access to an organization project",
		Args:  cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "share_project", map[string]any{"project": args[0], "org": true, "group": args[1], "permission": sharePerm})
		},
	}
	share.Flags().StringVarP(&sharePerm, "permission", "p", "rw", "Access: r or rw")

	unshare := &cobra.Command{
		Use:   "unshare <name> [group]",
		Short: "Remove a group's access to an organization project (every group's, with none named)",
		Args:  cobra.RangeArgs(1, 2),
		RunE: func(cmd *cobra.Command, args []string) error {
			call := map[string]any{"project": args[0], "org": true}
			if len(args) == 2 {
				call["group"] = args[1]
			}
			return orgCall(cmd, "unshare_project", call)
		},
	}

	var newName string
	transfer := &cobra.Command{
		Use:   "transfer <project>",
		Short: "Move one of your shared projects into your organization",
		Long: "Copies the project's shared facts and its group grants into <org>/<project>, removes\n" +
			"the grants from your own project, and points the old name at the new one for shares.\n" +
			"Nothing in your own memory is changed.",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			return orgCall(cmd, "transfer_project", map[string]any{"project": args[0], "name": newName})
		},
	}
	transfer.Flags().StringVar(&newName, "name", "", "Name in the organization (default: the same)")

	cmd.AddCommand(create, share, unshare, transfer)
	return cmd
}
