package mcpserver

import (
	"context"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
)

// addGroupTools registers group management and project-level sharing: the
// older sharing model, in which a group is granted standing access to a whole
// project. It predates the fact-level membership model in tools_membership
// and sharing_tools, and the two coexist. Groups and grants live on the
// server, so a local caller's calls are relayed there (addSharingTool).
func addGroupTools(server *mcp.Server, l llm.LLM) {
	// create_group
	addSharingTool(server,
		&mcp.Tool{
			Name:        "create_group",
			Annotations: annAdditive,
			Description: "Use on multi-user servers to create a new group for sharing projects. You become the owner and first member.\n\nArgs:\n    name: Group name (lowercase alphanumeric with hyphens). Created as <your-user>/name.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Name string `json:"name" jsonschema:"Group name (e.g. team-a)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if serverRoot == "" {
				return nil, nil, fmt.Errorf("permissions not configured on this server")
			}
			if err := permissions.CreateGroup(serverRoot, scope.User, input.Name); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Group %s/%s created.", scope.User, input.Name)}},
			}, nil, nil
		},
	)

	// delete_group
	addSharingTool(server,
		&mcp.Tool{
			Name:        "delete_group",
			Annotations: annDestructive,
			Description: "Use on multi-user servers to delete a group you own.\n\nArgs:\n    group: Group name (owner/name, or just name for your own group)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Group name (owner/name, or just name for your own group)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if err := permissions.DeleteGroup(serverRoot, scope.User, input.Group); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Group %s deleted.", permissions.OwnGroup(scope.User, input.Group))}},
			}, nil, nil
		},
	)

	// invite_to_group
	addSharingTool(server,
		&mcp.Tool{
			Name:        "invite_to_group",
			Annotations: annAdditive,
			Description: "Use on multi-user servers to invite a collaborator to your group. They must accept before gaining access.\n\nArgs:\n    group: Group name (owner/name, or just name for your own group)\n    user: Username to invite",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Group name (owner/name, or just name for your own group)"`
			User  string `json:"user" jsonschema:"Username to invite"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if err := permissions.InviteToGroup(serverRoot, scope.User, input.Group, input.User); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Invited %s to %s. They must accept the invitation.", input.User, permissions.OwnGroup(scope.User, input.Group))}},
			}, nil, nil
		},
	)

	// accept_invitation
	addSharingTool(server,
		&mcp.Tool{
			Name:        "accept_invitation",
			Annotations: annAdditive,
			Description: "Use on multi-user servers to accept a pending group invitation and gain access to shared projects.\n\nArgs:\n    group: Full group name (owner/name)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Full group name (owner/name)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if err := permissions.AcceptInvitation(serverRoot, scope.User, input.Group); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Accepted invitation to %s.", input.Group)}},
			}, nil, nil
		},
	)

	// list_groups
	addSharingTool(server,
		&mcp.Tool{
			Name:        "list_groups",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to see groups you own, belong to, and pending invitations.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			owned, member, pending, err := permissions.ListGroupsForUser(serverRoot, scope.User)
			if err != nil {
				return nil, nil, err
			}
			var lines []string
			if len(owned) > 0 {
				lines = append(lines, "Groups you own:")
				for _, g := range owned {
					lines = append(lines, "  "+g)
				}
			}
			if len(member) > 0 {
				lines = append(lines, "Groups you belong to:")
				for _, g := range member {
					lines = append(lines, "  "+g)
				}
			}
			if len(pending) > 0 {
				lines = append(lines, "Pending invitations:")
				for _, g := range pending {
					lines = append(lines, "  "+g)
				}
			}
			if len(lines) == 0 {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "No groups."}},
				}, nil, nil
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: strings.Join(lines, "\n")}},
			}, nil, nil
		},
	)

	// share_project
	addSharingTool(server,
		&mcp.Tool{
			Name:        "share_project",
			Annotations: annAdditive,
			Description: "Use on multi-user servers to grant a group read or read-write access to one of your named projects. The default project (everything captured outside a project) can't be shared.\n\nArgs:\n    project: Project name (required)\n    group: Group name (owner/name, or the bare name of a group you own)\n    permission: Access level — \"r\" (read) or \"rw\" (read-write)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project    string `json:"project" jsonschema:"Project name"`
			Group      string `json:"group" jsonschema:"Group name (owner/name, or the bare name of a group you own)"`
			Permission string `json:"permission" jsonschema:"Access level: r (read) or rw (read-write)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("sharing requires authenticated access")
			}
			// The default project holds everything captured outside a
			// project, so a single call would open the whole capture
			// stream to a group. Only named projects are shared.
			if input.Project == "" || input.Project == projects.DefaultProject {
				return nil, nil, fmt.Errorf("the default project can't be shared: it holds everything captured outside a project. Create a project for what you want to share (create_project), then share that")
			}
			projectName := input.Project
			projectPath, err := projectDir(scope.Root, projectName)
			if err != nil {
				return nil, nil, err
			}
			if _, err := os.Stat(projectPath); os.IsNotExist(err) {
				return nil, nil, fmt.Errorf("project %q not found", projectName)
			}
			if err := permissions.ShareProject(serverRoot, projectPath, scope.User, scope.User, input.Group, input.Permission); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Shared %s with %s (%s).", projectName, permissions.OwnGroup(scope.User, input.Group), input.Permission)}},
			}, nil, nil
		},
	)

	// unshare_project
	addSharingTool(server,
		&mcp.Tool{
			Name:        "unshare_project",
			Annotations: annDestructive,
			Description: "Use on multi-user servers to revoke group access from one of your projects.\n\nArgs:\n    project: Project name\n    group: Remove only this group's grant (empty: all grants)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project string `json:"project" jsonschema:"Project name"`
			Group   string `json:"group,omitempty" jsonschema:"Remove only this group's grant (empty: all grants)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("sharing requires authenticated access")
			}
			projectName := input.Project
			if projectName == "" {
				projectName = projects.DefaultProject
			}
			projectPath, err := existingProjectDir(scope.Root, projectName)
			if err != nil {
				return nil, nil, err
			}
			if err := permissions.UnshareProject(projectPath, scope.User, scope.User, input.Group); err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Removed sharing from %s.", projectName)}},
			}, nil, nil
		},
	)

	// list_shared_projects
	addSharingTool(server,
		&mcp.Tool{
			Name:        "list_shared_projects",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to see projects others have shared with you via your groups.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("sharing requires authenticated access")
			}
			reg := userRegistry.Load()
			if reg == nil {
				return nil, nil, fmt.Errorf("permissions not configured on this server")
			}

			// Get all groups the user is a member of.
			_, memberGroups, _, err := permissions.ListGroupsForUser(serverRoot, scope.User)
			if err != nil {
				return nil, nil, err
			}
			// Include owned groups too.
			ownedGroups, _, _, _ := permissions.ListGroupsForUser(serverRoot, scope.User)
			allGroups := append(ownedGroups, memberGroups...)

			if len(allGroups) == 0 {
				return &mcp.CallToolResult{
					Content: []mcp.Content{&mcp.TextContent{Text: "No shared projects (not a member of any groups)."}},
				}, nil, nil
			}

			lines, unreadable := sharedProjectLines(reg, scope.User, allGroups)
			result := "Projects shared with you:\n" + strings.Join(lines, "\n")
			if len(lines) == 0 {
				result = "No projects shared with you."
			}
			if unreadable > 0 {
				// Clients drop copies of spaces missing from a complete
				// listing, so a partial one must say so.
				result += "\n" + fmt.Sprintf(remotedb.IncompleteListingFormat, unreadable)
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// members_of_group
	//
	// Symmetry with list_groups: callers want to see who else is in a
	// group they own or belong to, not just enumerate group names.
	// Wraps permissions.GetGroupMembers, which validates that the
	// caller is the owner or a member before disclosing the roster.
	addSharingTool(server,
		&mcp.Tool{
			Name:        "members_of_group",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to see who else is in a group you own or belong to.\n\nArgs:\n    group: Group name (owner/name, or just name for your own group)\n    names: Return JSON with each person's display name: {\"group\", \"members\": [{\"account\", \"name\"}], \"pending\": [{\"account\"}]}; name is omitted when unknown, and invitees who have not joined are never named",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Group name (owner/name, or just name for your own group)"`
			Names bool   `json:"names,omitempty" jsonschema:"Return JSON with display names instead of the text listing"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			input.Group = permissions.OwnGroup(scope.User, input.Group)
			members, pending, err := permissions.GetGroupMembers(serverRoot, scope.User, input.Group)
			if err != nil {
				return nil, nil, err
			}
			if input.Names {
				// The default text listing stays as it is: clients parse
				// each of its lines as a bare account.
				return namedRoster(scope, input.Group, members, pending)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Group: %s\nMembers:\n", input.Group)
			for _, m := range members {
				fmt.Fprintf(&b, "  %s\n", m)
			}
			if len(pending) > 0 {
				b.WriteString("Pending:\n")
				for _, p := range pending {
					fmt.Fprintf(&b, "  %s\n", p)
				}
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: strings.TrimRight(b.String(), "\n")}},
			}, nil, nil
		},
	)
}

// sharedProjectLines scans every other user's projects for grants to
// one of groups, one listing line per matching grant, and counts the
// projects dirs and projects it could not read. Those are skipped, not
// fatal — one bad permissions file must not stop every user's sync —
// but the count is reported, because clients treat a space missing
// from a complete listing as access revoked and drop their copies. A
// user with no projects dir yet just has nothing to share.
func sharedProjectLines(reg *permissions.UserRegistry, self string, groups []string) (lines []string, unreadable int) {
	grants, unreadable := sharedProjectGrants(reg, self, groups)
	for _, g := range grants {
		lines = append(lines, fmt.Sprintf("  %s (group=%s, perms=%s)", g.Ref, g.Group, g.Perms))
	}
	return lines, unreadable
}

// sharedProjectGrants is sharedProjectLines' scan, one entry per grant.
func sharedProjectGrants(reg *permissions.UserRegistry, self string, groups []string) (grants []sharedGrant, unreadable int) {
	for _, user := range reg.AllUsers() {
		if user == self {
			continue // skip own projects
		}
		projectsDir := filepath.Join(reg.LookupRoot(user), "projects")
		entries, err := os.ReadDir(projectsDir)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			log.Printf("list_shared_projects: read %s's projects: %v", user, err)
			unreadable++
			continue
		}
		for _, entry := range entries {
			// A grant on the default project isn't honored (see
			// callerPermsOn), so it isn't listed either: a space missing
			// from the listing is one readers' clients drop.
			if !entry.IsDir() || entry.Name() == projects.DefaultProject {
				continue
			}
			pp, err := permissions.LoadProjectPermissions(filepath.Join(projectsDir, entry.Name()))
			if err != nil {
				log.Printf("list_shared_projects: %s/%s: %v", user, entry.Name(), err)
				unreadable++
				continue
			}
			if pp == nil {
				continue
			}
			for _, grant := range pp.Grants {
				for _, g := range groups {
					if grant.Group == g {
						grants = append(grants, sharedGrant{Ref: user + "/" + entry.Name(), Group: grant.Group, Perms: grant.Perms})
					}
				}
			}
		}
	}
	return grants, unreadable
}
