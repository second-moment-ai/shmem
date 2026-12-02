package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/orgs"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

func textResult(format string, args ...any) (*mcp.CallToolResult, any, error) {
	return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf(format, args...)}}}, nil, nil
}

// addOrgTools registers organization management. Like groups, the
// records live on the server, so a local caller's calls are relayed
// there (addSharingTool).
func addOrgTools(server *mcp.Server, l llm.LLM) {
	addSharingTool(server,
		&mcp.Tool{
			Name:        "org_status",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to see the organization this account belongs to: its name, your role, its members and admins, the organization projects you can reach, and invitations waiting for you. Sharing never crosses an organization.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			out, err := orgStatus(scopeFromRequest(request))
			if err != nil {
				return nil, nil, err
			}
			return textResult("%s", out)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "create_org",
			Annotations: annAdditive,
			Description: "Use to create an organization on a server that allows more than one. You become its first admin and leave the organization you were in, so you must first leave any group you share with people there.\n\nArgs:\n    slug: Short name (lowercase letters, digits, hyphens); it prefixes the organization's projects and groups, as in acme/eng-memory\n    name: Display name (default: the slug)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Slug string `json:"slug" jsonschema:"Short name, e.g. acme"`
			Name string `json:"name,omitempty" jsonschema:"Display name"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, cur, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if !multiOrg.Load() {
				return nil, nil, fmt.Errorf("%w (%s), which everyone on it belongs to", orgs.ErrSingleOrg, cur)
			}
			if def, _ := s.Default(); cur != def {
				return nil, nil, fmt.Errorf("you are in the organization %q; leave it (leave_org) before creating another", cur)
			}
			if why, err := moveBlockers(scope.User); err != nil {
				return nil, nil, err
			} else if why != "" {
				return nil, nil, fmt.Errorf("cannot create an organization yet: %s", why)
			}
			if err := s.Create(input.Slug, input.Name, scope.User, isAccount); err != nil {
				return nil, nil, err
			}
			return textResult("Created organization %s. You are its admin. Invite people with invite_to_org (CLI: shmem org invite <email>); its projects are named %s/<name>.", input.Slug, input.Slug)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "invite_to_org",
			Annotations: annAdditive,
			Description: "Use as an organization admin to invite someone to your organization by email (or account id). They are told in their next session and must accept; accepting moves them out of the organization they are in.\n\nArgs:\n    email: The invitee's email or account id\n    role: member (default) or admin",
		},
		func(ctx context.Context, request *mcp.CallToolRequest, input struct {
			Email string `json:"email" jsonschema:"The invitee's email or account id"`
			Role  string `json:"role,omitempty" jsonschema:"member (default) or admin"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			role, err := orgs.ParseRole(input.Role)
			if err != nil {
				return nil, nil, err
			}
			if err := s.Invite(slug, scope.User, input.Email, role, accountEmails); err != nil {
				return nil, nil, err
			}
			msg := fmt.Sprintf("Invited %s to %s as %s. They must accept (accept_org_invitation, or shmem org accept %s).", input.Email, slug, role, slug)
			if d := orgDir(); d != nil && !hasAccount(input.Email) {
				o, _ := s.Get(slug)
				inviter := scope.User
				if emails := accountEmails(scope.User); len(emails) > 0 {
					inviter = emails[0]
				}
				if derr := d.Invite(ctx, strings.TrimSpace(input.Email), o.Name, inviter); derr != nil {
					msg += fmt.Sprintf(" The sign-in invitation could not be sent (%v), so they may not be able to sign in to this server yet.", derr)
				} else {
					msg += " A sign-in invitation was emailed to them."
				}
			}
			return textResult("%s", msg)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "cancel_org_invitation",
			Annotations: annDestructive,
			Description: "Use as an organization admin to withdraw a pending invitation.\n\nArgs:\n    email: The invitee's email or account id, as invited",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Email string `json:"email" jsonschema:"The invitee's email or account id"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if err := s.CancelInvite(slug, scope.User, input.Email); err != nil {
				return nil, nil, err
			}
			return textResult("Withdrew the invitation of %s to %s.", input.Email, slug)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "accept_org_invitation",
			Annotations: annAdditive,
			Description: "Use to accept an invitation to an organization. This moves the account out of its current organization, so it must first leave any group it shares with people there. Its private memory and its own projects stay with it.\n\nArgs:\n    org: The organization's slug, from the invitation",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Org string `json:"org" jsonschema:"The organization's slug"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, cur, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			target, err := s.Get(input.Org)
			if err != nil {
				// An organization that does not exist and one that never
				// invited the caller answer alike.
				return nil, nil, fmt.Errorf("%w to %s", orgs.ErrNoInvite, input.Org)
			}
			if cur != input.Org {
				if why, err := moveBlockers(scope.User); err != nil {
					return nil, nil, err
				} else if why != "" {
					return nil, nil, fmt.Errorf("cannot join %s yet: %s", input.Org, why)
				}
			}
			if err := s.Accept(input.Org, scope.User, accountEmails(scope.User)); err != nil {
				return nil, nil, err
			}
			if cur != input.Org {
				revokeGrantsOf(s, cur, scope.User)
			}
			return textResult("Joined %s (%s). Its admins can read the organization's projects and see who its members are. They cannot see your private memory, or anything you have not shared.", target.Name, input.Org)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "decline_org_invitation",
			Annotations: annDestructive,
			Description: "Use to turn down an invitation to an organization.\n\nArgs:\n    org: The organization's slug, from the invitation",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Org string `json:"org" jsonschema:"The organization's slug"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, _, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if err := s.Decline(input.Org, scope.User, accountEmails(scope.User)); err != nil {
				if errors.Is(err, orgs.ErrNotFound) {
					err = fmt.Errorf("%w to %s", orgs.ErrNoInvite, input.Org)
				}
				return nil, nil, err
			}
			return textResult("Declined the invitation to %s.", input.Org)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "set_org_role",
			Annotations: annAdditive,
			Description: "Use as an organization admin to make a member an admin, or an admin a member. An organization keeps at least one admin.\n\nArgs:\n    account: The member's account id\n    role: admin or member",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Account string `json:"account" jsonschema:"The member's account id"`
			Role    string `json:"role" jsonschema:"admin or member"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if strings.TrimSpace(input.Role) == "" {
				return nil, nil, fmt.Errorf("role is required (admin or member)")
			}
			role, err := orgs.ParseRole(input.Role)
			if err != nil {
				return nil, nil, err
			}
			if def, _ := s.Default(); slug == def && !isAccount(input.Account) {
				return nil, nil, fmt.Errorf("%w: %s is not an account on this server", orgs.ErrNotMember, input.Account)
			}
			if err := s.SetRole(slug, scope.User, input.Account, role); err != nil {
				return nil, nil, err
			}
			return textResult("%s is now %s of %s.", input.Account, withArticle(role), slug)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "remove_org_member",
			Annotations: annDestructive,
			Description: "Use as an organization admin to remove a member. They lose the organization's projects and groups at once and fall back to the server's default organization. What they shared stays in the organization's projects; their private memory stays theirs.\n\nArgs:\n    account: The member's account id",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Account string `json:"account" jsonschema:"The member's account id"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if input.Account == scope.User {
				return nil, nil, fmt.Errorf("to leave %s yourself, use leave_org", slug)
			}
			if err := s.Remove(slug, scope.User, input.Account); err != nil {
				return nil, nil, err
			}
			changed, err := permissions.StripAccount(serverRoot, input.Account)
			if err != nil {
				return nil, nil, fmt.Errorf("%s was removed from %s, but its group memberships could not be cleared: %w", input.Account, slug, err)
			}
			msg := fmt.Sprintf("Removed %s from %s.", input.Account, slug)
			if len(changed) > 0 {
				msg += " Group ties cut: " + strings.Join(changed, ", ") + "."
			}
			// The removed member still owns their groups, so the grants
			// those groups held on this organization's projects go too.
			if adminsOnly := revokeGrantsOf(s, slug, input.Account); len(adminsOnly) > 0 {
				msg += fmt.Sprintf(" These organization projects were shared only through %s's own groups, so only admins can reach them until you grant another group (share_project, or shmem org project share): %s.", input.Account, strings.Join(adminsOnly, ", "))
			}
			return textResult("%s", msg)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "leave_org",
			Annotations: annDestructive,
			Description: "Use to leave your organization for the server's default one. You must first leave any group you share with its people, and its last admin cannot leave. What you shared stays in its projects.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if def, _ := s.Default(); slug == def {
				return nil, nil, orgs.ErrDefaultOrg
			}
			if why, err := moveBlockers(scope.User); err != nil {
				return nil, nil, err
			} else if why != "" {
				return nil, nil, fmt.Errorf("cannot leave %s yet: %s", slug, why)
			}
			left, err := s.Leave(scope.User)
			if err != nil {
				return nil, nil, err
			}
			revokeGrantsOf(s, left, scope.User)
			return textResult("Left %s.", left)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "set_org_settings",
			Annotations: annAdditive,
			Description: "Use as an organization admin to change its settings.\n\nArgs:\n    member_create_projects: Whether members who are not admins may create organization projects (default true)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			MemberCreateProjects *bool `json:"member_create_projects,omitempty" jsonschema:"Whether members who are not admins may create organization projects"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, _, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			if input.MemberCreateProjects == nil {
				return nil, nil, fmt.Errorf("nothing to change: set member_create_projects")
			}
			if err := s.SetSettings(slug, scope.User, func(st *orgs.Settings) error {
				st.MemberCreateProjects = input.MemberCreateProjects
				return nil
			}); err != nil {
				return nil, nil, err
			}
			return textResult("%s: members may create organization projects: %v.", slug, *input.MemberCreateProjects)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "create_org_project",
			Annotations: annAdditive,
			Description: "Use to create a project owned by your organization, named <org>/<name>. It outlives any one member's account. Its admins can always read and write it; everyone else reaches it through a group grant. Share into it by naming it as a share target.\n\nArgs:\n    name: Project name\n    description: Optional description\n    group: Group to grant (owner/name, or the bare name of a group you own). Default for a non-admin: a group of yours named after the project, created if needed\n    permission: r or rw for that group (default rw)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Name        string `json:"name" jsonschema:"Project name"`
			Description string `json:"description,omitempty" jsonschema:"Optional description"`
			Group       string `json:"group,omitempty" jsonschema:"Group to grant access"`
			Permission  string `json:"permission,omitempty" jsonschema:"r or rw (default rw)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			s, slug, role, err := callerOrg(scope)
			if err != nil {
				return nil, nil, err
			}
			path, err := newOrgProject(s, slug, role, scope.User, input.Name, input.Description)
			if err != nil {
				return nil, nil, err
			}
			granted, err := grantNewOrgProject(path, slug, role, scope.User, input.Name, input.Group, input.Permission)
			if err != nil {
				return nil, nil, fmt.Errorf("created %s/%s, but granting access failed: %w", slug, input.Name, err)
			}
			return textResult("Created %s/%s.%s", slug, input.Name, granted)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "transfer_project",
			Annotations: annAdditive,
			Description: "Use to move one of your shared projects into your organization, so it no longer depends on your account. The organization's copy, <org>/<name>, takes the project's shared facts and its group grants; the old name keeps working for shares. Facts in your own memory are not touched.\n\nArgs:\n    project: One of your projects\n    name: Name in the organization (default: the same)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Project string `json:"project" jsonschema:"One of your projects"`
			Name    string `json:"name,omitempty" jsonschema:"Name in the organization"`
		}) (*mcp.CallToolResult, any, error) {
			out, err := transferProject(l, scopeFromRequest(request), input.Project, input.Name)
			if err != nil {
				return nil, nil, err
			}
			return textResult("%s", out)
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "remove_from_group",
			Annotations: annDestructive,
			Description: "Use to remove a member, or withdraw an invitation, from a group you own (or, as an organization admin, one of the organization's groups).\n\nArgs:\n    group: Group name (owner/name, or just name for your own group)\n    user: Account to remove",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Group name"`
			User  string `json:"user" jsonschema:"Account to remove"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if err := permissions.RemoveFromGroup(serverRoot, scope.User, input.Group, input.User); err != nil {
				return nil, nil, err
			}
			return textResult("Removed %s from %s.", input.User, permissions.OwnGroup(scope.User, input.Group))
		},
	)

	addSharingTool(server,
		&mcp.Tool{
			Name:        "leave_group",
			Annotations: annDestructive,
			Description: "Use to leave a group you belong to, or to turn down an invitation to one. You lose the projects it was granted.\n\nArgs:\n    group: Full group name (owner/name)",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Group string `json:"group" jsonschema:"Full group name (owner/name)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("groups require authenticated access")
			}
			if err := permissions.LeaveGroup(serverRoot, scope.User, input.Group); err != nil {
				return nil, nil, err
			}
			return textResult("Left %s.", input.Group)
		},
	)
}

func withArticle(r orgs.Role) string {
	if r == orgs.RoleAdmin {
		return "an admin"
	}
	return "a member"
}

// hasAccount reports whether an invitation's address already names an
// account here, by id or by sign-in email.
func hasAccount(address string) bool {
	address = strings.TrimSpace(address)
	for _, a := range knownAccounts() {
		if strings.EqualFold(a, address) {
			return true
		}
		for _, e := range accountEmails(a) {
			if strings.EqualFold(e, address) {
				return true
			}
		}
	}
	return false
}

// orgStatus renders org_status.
func orgStatus(scope RequestScope) (string, error) {
	s, slug, role, err := callerOrg(scope)
	if err != nil {
		return "", err
	}
	o, err := s.Get(slug)
	if err != nil {
		return "", err
	}
	def, _ := s.Default()
	var b strings.Builder
	fmt.Fprintf(&b, "Organization: %s (%s)\n", o.Name, slug)
	if slug == def {
		b.WriteString("  This is the server's default organization: every account no other organization lists.\n")
	}
	fmt.Fprintf(&b, "Your role: %s\n", role)

	// A default organization can hold strangers (a public server), so
	// only its admins see who is in it. Anyone sees who the admins are.
	if slug != def || role == orgs.RoleAdmin {
		members, err := s.Members(slug, knownAccounts())
		if err != nil {
			return "", err
		}
		names := namesFor(scope)
		accounts := make([]string, 0, len(members))
		for a := range members {
			accounts = append(accounts, a)
		}
		sort.Strings(accounts)
		fmt.Fprintf(&b, "Members (%d):\n", len(accounts))
		for _, a := range accounts {
			label := a
			if names != nil {
				if n := names(a); n != "" {
					label = fmt.Sprintf("%s (%s)", a, n)
				}
			}
			fmt.Fprintf(&b, "  %s  %s\n", label, members[a])
		}
	} else if admins := o.Admins(); len(admins) > 0 {
		fmt.Fprintf(&b, "Admins: %s\n", strings.Join(admins, ", "))
	}
	if role == orgs.RoleAdmin {
		if len(o.Invites) > 0 {
			b.WriteString("Invitations sent:\n")
			for _, inv := range o.Invites {
				fmt.Fprintf(&b, "  %s  %s  (by %s, %s)\n", inv.Email, inv.Role, inv.By, inv.At.Format("2006-01-02"))
			}
		}
		fmt.Fprintf(&b, "Settings:\n  members may create organization projects: %v\n", o.Settings.MembersCreateProjects())
		if groups, _ := permissions.OrgGroups(serverRoot, slug); len(groups) > 0 {
			fmt.Fprintf(&b, "Organization groups: %s\n", strings.Join(groups, ", "))
		}
	}
	if grants, _ := orgProjectGrants(scope.User); len(grants) > 0 {
		b.WriteString("Organization projects you can reach:\n")
		seen := map[string]bool{}
		for _, g := range grants {
			if seen[g.Ref] || g.Others {
				continue
			}
			seen[g.Ref] = true
			fmt.Fprintf(&b, "  %s (%s)\n", g.Ref, g.Perms)
		}
	}
	invites, groups := pendingInvitations(scope.User)
	if len(invites)+len(groups) > 0 {
		b.WriteString("Invitations waiting for you:\n")
		for _, inv := range invites {
			fmt.Fprintf(&b, "  organization %s (%s) as %s: accept_org_invitation / shmem org accept %s\n", inv.Org, inv.Name, inv.Role, inv.Org)
		}
		for _, g := range groups {
			fmt.Fprintf(&b, "  group %s: accept_invitation / shmem admin group accept %s\n", g, g)
		}
	}
	if multiOrg.Load() && slug == def {
		b.WriteString("This server allows more organizations: create_org / shmem org create <slug>.\n")
	}
	return strings.TrimRight(b.String(), "\n"), nil
}

// newOrgProject creates an organization project's directory and its
// permissions file, with no grants, and returns its path.
func newOrgProject(s *orgs.Store, slug string, role orgs.Role, user, name, description string) (string, error) {
	if err := projects.ValidateProjectName(name); err != nil {
		return "", err
	}
	if name == projects.DefaultProject {
		return "", fmt.Errorf("%q cannot be an organization project's name", name)
	}
	o, err := s.Get(slug)
	if err != nil {
		return "", err
	}
	if role != orgs.RoleAdmin && !o.Settings.MembersCreateProjects() {
		return "", fmt.Errorf("%w: in %s only admins create organization projects", permissions.ErrPermissionDenied, slug)
	}
	path := orgProjectPath(s, slug, name)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", fmt.Errorf("create projects dir: %w", err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("project %s/%s already exists", slug, name)
		}
		return "", fmt.Errorf("create project dir: %w", err)
	}
	if description != "" {
		_ = os.WriteFile(filepath.Join(path, "description"), []byte(description+"\n"), 0600)
	}
	if err := permissions.InitOrgProject(path, slug, user); err != nil {
		_ = os.RemoveAll(path)
		return "", err
	}
	return path, nil
}

// grantNewOrgProject gives a new organization project its first grant
// and says what it did. A member who names no group gets a group of
// their own named after the project, so the project they created is one
// they can reach and invite people to. An admin who names none gets
// nothing extra: admins reach every project.
func grantNewOrgProject(path, slug string, role orgs.Role, user, name, group, perm string) (string, error) {
	if perm == "" {
		perm = permissions.PermRW
	}
	created := false
	if group == "" {
		if role == orgs.RoleAdmin {
			return " Its admins can read and write it; grant a group with share_project.", nil
		}
		group = user + "/" + name
		err := permissions.CreateGroup(serverRoot, user, name)
		switch {
		case err == nil:
			created = true
		case !errors.Is(err, permissions.ErrGroupExists):
			return "", err
		}
	}
	full, err := permissions.GrantOrgProject(serverRoot, path, slug, user, group, perm)
	if err != nil {
		return "", err
	}
	msg := fmt.Sprintf(" Granted %s to %s", perm, full)
	if created {
		msg += " (a new group of yours; invite people with invite_to_group, or shmem admin group invite)"
	}
	return msg + ".", nil
}

// transferProject copies one of the caller's shared projects into their
// organization and points the old name at it.
func transferProject(l llm.LLM, scope RequestScope, project, name string) (string, error) {
	s, slug, role, err := callerOrg(scope)
	if err != nil {
		return "", err
	}
	if strings.Contains(project, "/") {
		return "", fmt.Errorf("name one of your own projects, without an owner")
	}
	if err := projects.ValidateProjectName(project); err != nil {
		return "", err
	}
	if name == "" {
		name = project
	}
	if to, ok := s.Redirect(scope.User + "/" + project); ok {
		return "", fmt.Errorf("%s already moved to %s", project, to)
	}
	// An account with no root of its own is served from the server's.
	srcPath := filepath.Join(rootOf(scope), "projects", project)
	srcPerms, err := permissions.LoadProjectPermissions(srcPath)
	if err != nil {
		return "", err
	}

	// Read the project's memberships and facts from the caller's root.
	src := scope
	src.Project = project
	memDB, _, release, err := cachedDB(l, src)
	if err != nil {
		return "", err
	}
	var rows []store.Membership
	since := time.Time{}
	for {
		page, err := memDB.Store.MembershipsSince(since, 5000, project)
		if err != nil {
			release()
			return "", err
		}
		rows = append(rows, page...)
		if len(page) < 5000 {
			break
		}
		since = page[len(page)-1].TS
	}
	ids := make([]types.FactID, 0, len(rows))
	seen := map[types.FactID]bool{}
	for _, m := range rows {
		if !seen[m.FactID] {
			seen[m.FactID] = true
			ids = append(ids, m.FactID)
		}
	}
	var facts []types.Fact
	for start := 0; start < len(ids); start += 500 {
		batch, err := memDB.Store.GetMany(ids[start:min(start+500, len(ids))])
		if err != nil {
			release()
			return "", err
		}
		facts = append(facts, batch...)
	}
	release()
	if _, statErr := os.Stat(srcPath); os.IsNotExist(statErr) && len(rows) == 0 {
		return "", fmt.Errorf("project %q not found", project)
	}

	dstPath, err := newOrgProject(s, slug, role, scope.User, name, "")
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(filepath.Join(srcPath, "description")); err == nil {
		_ = os.WriteFile(filepath.Join(dstPath, "description"), data, 0600)
	}
	fail := func(err error) (string, error) {
		_ = os.RemoveAll(dstPath)
		return "", err
	}

	// Write the facts and their memberships into the organization's
	// root, keeping each membership's sharer and time.
	dst := RequestScope{Root: s.Root(slug), User: scope.User, Project: name, CrossUser: true, Owner: slug, Org: slug}
	err = withWriteLockScoped(dst, func() error {
		dstDB, path, release, err := cachedDB(l, dst)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)
		for _, f := range facts {
			existing, err := dstDB.Store.Get(f.ID)
			if err != nil {
				return err
			}
			if existing != nil {
				continue
			}
			// In an organization's root every fact is a copy held for
			// its memberships, as a fact shared into another account's
			// project is: it carries only what may cross accounts.
			meta := map[string]string{}
			for k, v := range f.Metadata {
				if store.Travels(k) && k != store.ViaKey && k != store.ReplicaClaimKey {
					meta[k] = v
				}
			}
			meta[store.ViaKey] = store.ViaWire
			owner := f.OwnerUser
			if owner == "" {
				owner = scope.User
			}
			if _, err := dstDB.InsertFact(types.Fact{
				ID: f.ID, Content: f.Content, Source: f.Source, Timestamp: f.Timestamp,
				CallerUser: f.CallerUser, OwnerUser: owner, CallerAgent: f.CallerAgent, Metadata: meta,
			}); err != nil {
				return fmt.Errorf("copy fact %s: %w", f.ID, err)
			}
		}
		for _, m := range rows {
			actor := m.Actor
			if actor == "" {
				actor = scope.User
			}
			if _, err := dstDB.Store.AddMembership(m.FactID, name, actor, m.TS); err != nil {
				return fmt.Errorf("copy membership %s: %w", m.FactID, err)
			}
		}
		return dstDB.Save()
	})
	if err != nil {
		return fail(err)
	}

	// Carry the grants over, then take them off the old project so its
	// readers see one copy, and point the old name at the new one.
	var carried []string
	if srcPerms != nil {
		for _, g := range srcPerms.Grants {
			full, err := permissions.GrantOrgProject(serverRoot, dstPath, slug, scope.User, g.Group, g.Perms)
			if err != nil {
				return fail(fmt.Errorf("carry grant to %s: %w", g.Group, err))
			}
			carried = append(carried, full+" ("+g.Perms+")")
		}
	}
	extra := ""
	if len(carried) == 0 {
		if extra, err = grantNewOrgProject(dstPath, slug, role, scope.User, name, "", ""); err != nil {
			return fail(err)
		}
	}
	if srcPerms != nil && len(srcPerms.Grants) > 0 {
		if err := permissions.UnshareProject(srcPath, scope.User, scope.User, ""); err != nil {
			return "", fmt.Errorf("%s/%s is ready, but the old project's grants could not be removed: %w", slug, name, err)
		}
	}
	if err := s.AddRedirect(scope.User+"/"+project, slug+"/"+name); err != nil {
		return "", fmt.Errorf("%s/%s is ready, but the old name could not be pointed at it: %w", slug, name, err)
	}
	msg := fmt.Sprintf("Moved %s to %s/%s: %d facts, with who shared each.", project, slug, name, len(ids))
	if len(carried) > 0 {
		msg += " Grants carried over: " + strings.Join(carried, ", ") + "."
	}
	msg += extra
	msg += fmt.Sprintf(" Shares aimed at %s/%s or at your %s now land there; point share rules that name it at %s/%s when convenient. Your own memory was not changed.", scope.User, project, project, slug, name)
	return msg, nil
}

// revokeGrantsOf takes every grant to a group owned by account off the
// projects of the organization slug, for an account that has left it:
// the account still owns those groups, so a grant left standing would
// hand its projects back the day it rejoined. It returns the projects
// that now have no grant at all, which only admins can reach.
func revokeGrantsOf(s *orgs.Store, slug, account string) (adminsOnly []string) {
	dir := filepath.Join(s.Root(slug), "projects")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		pp, err := permissions.LoadProjectPermissions(path)
		if err != nil || pp == nil {
			continue
		}
		left := len(pp.Grants)
		for _, g := range pp.Grants {
			if strings.HasPrefix(g.Group, account+"/") {
				if err := permissions.RevokeOrgProject(path, account, g.Group); err == nil {
					left--
				}
			}
		}
		if left == 0 && len(pp.Grants) > 0 {
			adminsOnly = append(adminsOnly, slug+"/"+entry.Name())
		}
	}
	sort.Strings(adminsOnly)
	return adminsOnly
}
