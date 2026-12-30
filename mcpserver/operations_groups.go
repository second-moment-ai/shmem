package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/ops"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
)

// Groups, people and projects as operations. Groups and project grants
// live on the server (serverRoot); a project is a tag on the caller's
// facts with a config dir under their root.

func init() {
	for _, op := range []ops.Handler{
		opGroupsCreate, opGroupsDelete, opGroupsInvite, opGroupsAccept, opGroupsList, opGroupsMembers,
		opPeopleList,
		opProjectsList, opProjectsCreate, opProjectsGet, opProjectsDelete, opProjectsRename,
	} {
		operations.Add(op)
	}
	for tool, names := range map[string][]string{
		"create_group":      {"groups.create"},
		"delete_group":      {"groups.delete"},
		"invite_to_group":   {"groups.invite"},
		"accept_invitation": {"groups.accept"},
		"list_groups":       {"groups.list"},
		"members_of_group":  {"groups.members"},
		"people":            {"people.list"},
		"list_projects":     {"projects.list"},
		"create_project":    {"projects.create"},
		"project_info":      {"projects.get"},
		"delete_project":    {"projects.delete"},
		"rename_project":    {"projects.rename"},
	} {
		toolOperations[tool] = names
	}
}

// classifyGroups is classify, knowing the group and project errors.
func classifyGroups(err error) error {
	var oe *ops.Error
	switch {
	case err == nil:
		return nil
	case errors.As(err, &oe):
		return err
	case errors.Is(err, permissions.ErrGroupNotFound), errors.Is(err, permissions.ErrNoPendingInvite):
		return ops.Wrap(ops.NotFound, err)
	case errors.Is(err, permissions.ErrGroupExists), errors.Is(err, permissions.ErrAlreadyMember), errors.Is(err, permissions.ErrAlreadyPending):
		return ops.Wrap(ops.Conflict, err)
	case errors.Is(err, permissions.ErrNotGroupOwner), errors.Is(err, permissions.ErrUserNotInGroup), errors.Is(err, permissions.ErrPermissionDenied):
		return ops.Wrap(ops.Forbidden, err)
	case errors.Is(err, permissions.ErrInvalidGroupName), errors.Is(err, projects.ErrInvalidName):
		return ops.Wrap(ops.Invalid, err)
	}
	return classify(err)
}

// groupOf is the group a request names: Group as given (owner/name, or a
// bare name for the caller's own), else the owner and name of an HTTP
// path.
func groupOf(group, owner, name string) string {
	if group != "" {
		return group
	}
	if owner != "" && name != "" {
		return owner + "/" + name
	}
	return name
}

// needCaller refuses an unauthenticated caller with msg, the
// message each group tool has always given.
func needCaller(c ops.Caller, msg string) error {
	if c.User == "" {
		return ops.Errorf(ops.Unauthenticated, "%s", msg)
	}
	return nil
}

// groupIn names a group: Group in a tool's arguments or a JSON body, or
// the owner and name of an HTTP path (/v1/groups/{owner}/{name}/…).
type groupIn struct {
	Group string `json:"group,omitempty"`
	Owner string `path:"owner" json:"-"`
	Name  string `path:"name" json:"-"`
}

func (g groupIn) group() string { return groupOf(g.Group, g.Owner, g.Name) }

// Group is a group, by its full owner/name.
type Group struct {
	Group string `json:"group"`
}

// --- groups.create ---

type groupsCreateIn struct {
	Name string `json:"name"`
}

var opGroupsCreate = &ops.Op[groupsCreateIn, Group]{
	Info: ops.Info{Name: "groups.create", Summary: "Create a group the caller owns and is the first member of.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/groups"}},
	Run: func(_ context.Context, c ops.Caller, in groupsCreateIn) (Group, error) {
		if err := needCaller(c, "groups require authenticated access"); err != nil {
			return Group{}, err
		}
		if serverRoot == "" {
			return Group{}, ops.Errorf(ops.Unavailable, "permissions not configured on this server")
		}
		if err := permissions.CreateGroup(serverRoot, c.User, in.Name); err != nil {
			return Group{}, classifyGroups(err)
		}
		return Group{Group: c.User + "/" + in.Name}, nil
	},
}

// --- groups.delete ---

// grantRoots lists the data roots whose projects may hold a grant to a
// group. Any account may: a member can share a project of their own
// with it. Beside the registered accounts' roots it takes the server
// root (a key with no root of its own) and every directory under
// users/, which reaches an account whose keys are all revoked. An
// account whose root is elsewhere and whose keys are all revoked is not
// reached.
func grantRoots() []string {
	seen := map[string]bool{}
	var roots []string
	add := func(root string) {
		if root != "" && !seen[root] {
			seen[root] = true
			roots = append(roots, root)
		}
	}
	reg := userRegistry.Load()
	for _, u := range reg.AllUsers() {
		add(reg.LookupRoot(u))
	}
	add(serverRoot)
	entries, _ := os.ReadDir(filepath.Join(serverRoot, "users"))
	for _, e := range entries {
		if e.IsDir() {
			add(filepath.Join(serverRoot, "users", e.Name()))
		}
	}
	return roots
}

var opGroupsDelete = &ops.Op[groupIn, Group]{
	Info: ops.Info{Name: "groups.delete", Summary: "Delete a group the caller owns, and every grant to it.",
		Kind: ops.Write, HTTP: ops.Route{Method: "DELETE", Path: "/v1/groups/{owner}/{name}"}},
	Run: func(_ context.Context, c ops.Caller, in groupIn) (Group, error) {
		if err := needCaller(c, "groups require authenticated access"); err != nil {
			return Group{}, err
		}
		if err := permissions.DeleteGroup(serverRoot, c.User, in.group(), grantRoots()); err != nil {
			return Group{}, classifyGroups(err)
		}
		return Group{Group: permissions.OwnGroup(c.User, in.group())}, nil
	},
}

// --- groups.invite ---

type groupsInviteIn struct {
	Group string `json:"group,omitempty"`
	Owner string `path:"owner" json:"-"`
	Name  string `path:"name" json:"-"`
	User  string `json:"user"`
}

func (g groupsInviteIn) group() string { return groupOf(g.Group, g.Owner, g.Name) }

// Invitation is a pending invitation to a group.
type Invitation struct {
	Group string `json:"group"`
	User  string `json:"user"`
}

var opGroupsInvite = &ops.Op[groupsInviteIn, Invitation]{
	Info: ops.Info{Name: "groups.invite", Summary: "Invite an account to a group the caller owns; they must accept.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/groups/{owner}/{name}/invitations"}},
	Run: func(_ context.Context, c ops.Caller, in groupsInviteIn) (Invitation, error) {
		if err := needCaller(c, "groups require authenticated access"); err != nil {
			return Invitation{}, err
		}
		if err := permissions.InviteToGroup(serverRoot, c.User, in.group(), in.User); err != nil {
			return Invitation{}, classifyGroups(err)
		}
		return Invitation{Group: permissions.OwnGroup(c.User, in.group()), User: in.User}, nil
	},
}

// --- groups.accept ---

var opGroupsAccept = &ops.Op[groupIn, Group]{
	Info: ops.Info{Name: "groups.accept", Summary: "Accept a pending invitation to a group.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/groups/{owner}/{name}/accept"}},
	Run: func(_ context.Context, c ops.Caller, in groupIn) (Group, error) {
		if err := needCaller(c, "groups require authenticated access"); err != nil {
			return Group{}, err
		}
		if err := permissions.AcceptInvitation(serverRoot, c.User, in.group()); err != nil {
			return Group{}, classifyGroups(err)
		}
		// As named: accepting takes the full owner/name.
		return Group{Group: in.group()}, nil
	},
}

// --- groups.list ---

// Groups are the groups the caller owns, belongs to, and is invited to.
type Groups struct {
	Owned   []string `json:"owned"`
	Member  []string `json:"member"`
	Pending []string `json:"pending"`
}

var opGroupsList = &ops.Op[struct{}, Groups]{
	Info: ops.Info{Name: "groups.list", Summary: "Groups the caller owns, belongs to, and is invited to.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/groups"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (Groups, error) {
		if err := needCaller(c, "groups require authenticated access"); err != nil {
			return Groups{}, err
		}
		owned, member, pending, err := permissions.ListGroupsForUser(serverRoot, c.User)
		if err != nil {
			return Groups{}, classifyGroups(err)
		}
		return Groups{Owned: nonNil(owned), Member: nonNil(member), Pending: nonNil(pending)}, nil
	},
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// --- groups.members ---

// GroupMembers is a group's roster. Members carry display names where
// known; invitees who haven't joined are never named.
type GroupMembers struct {
	Group   string   `json:"group"`
	Members []Person `json:"members"`
	Pending []Person `json:"pending"`
}

var opGroupsMembers = &ops.Op[groupIn, GroupMembers]{
	Info: ops.Info{Name: "groups.members", Summary: "Who is in a group the caller owns or belongs to.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/groups/{owner}/{name}/members"}},
	Run: func(_ context.Context, c ops.Caller, in groupIn) (GroupMembers, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return GroupMembers{}, err
		}
		group := permissions.OwnGroup(c.User, in.group())
		members, pending, err := permissions.GetGroupMembers(serverRoot, c.User, group)
		if err != nil {
			return GroupMembers{}, classifyGroups(err)
		}
		names := namesFor(scopeOf(c))
		always := func(string) bool { return true }
		never := func(string) bool { return false }
		return GroupMembers{Group: group, Members: people(names, members, always), Pending: people(names, pending, never)}, nil
	},
}

// --- people.list ---

// People are the caller and the people in their groups, with display
// names where known and allowed.
type People struct {
	People []Person `json:"people"`
}

var opPeopleList = &ops.Op[struct{}, People]{
	Info: ops.Info{Name: "people.list", Summary: "Display names of the caller and the people in their groups.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/people"}},
	Run: func(_ context.Context, c ops.Caller, _ struct{}) (People, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return People{}, err
		}
		accounts, confirmed, err := peopleVisibleTo(c.User)
		if err != nil {
			return People{}, classifyGroups(err)
		}
		return People{People: people(namesFor(scopeOf(c)), accounts, func(a string) bool { return confirmed[a] })}, nil
	},
}

// --- projects.list ---

// ProjectEntry is one of the caller's projects.
type ProjectEntry struct {
	Name        string `json:"name"`
	Facts       int    `json:"facts"`
	Description string `json:"description,omitempty"`
	// LocalOnly marks a project that stays on this machine (a local
	// server's only).
	LocalOnly bool `json:"local_only,omitempty"`
	// Current marks the project named as current.
	Current bool `json:"current"`
}

// Projects are the caller's projects, by name.
type Projects struct {
	Projects []ProjectEntry `json:"projects"`
}

type projectsListIn struct {
	// Current names the project to mark as current (default: default).
	Current string `query:"current" json:"current,omitempty"`
}

var opProjectsList = &ops.Op[projectsListIn, Projects]{
	Info: ops.Info{Name: "projects.list", Summary: "The caller's projects, with their fact counts.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/projects"}},
	Run: func(_ context.Context, c ops.Caller, in projectsListIn) (Projects, error) {
		current := projects.DisplayName(in.Current)
		if c.User == "" && in.Current == "" {
			// This machine's own user: the project its commands run in.
			current = projects.GetCurrentProject()
		}
		p, err := projectsOf(scopeOf(c), current)
		return p, classifyGroups(err)
	},
}

// --- projects.create ---

type projectsCreateIn struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// Project is a project, by name.
type Project struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

var opProjectsCreate = &ops.Op[projectsCreateIn, Project]{
	Info: ops.Info{Name: "projects.create", Summary: "Register a project tag, with a config dir for its ignore rules and grants.",
		Kind: ops.Write, HTTP: ops.Route{Method: "POST", Path: "/v1/projects"}},
	Run: func(_ context.Context, c ops.Caller, in projectsCreateIn) (Project, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return Project{}, err
		}
		if err := projects.ValidateProjectName(in.Name); err != nil {
			return Project{}, ops.Wrap(ops.Invalid, err)
		}
		projectPath := filepath.Join(c.Root, "projects", in.Name)
		if err := os.MkdirAll(filepath.Dir(projectPath), 0700); err != nil {
			return Project{}, classifyGroups(fmt.Errorf("create projects dir: %w", err))
		}
		if err := os.Mkdir(projectPath, 0700); err != nil {
			if os.IsExist(err) {
				return Project{}, ops.Errorf(ops.Conflict, "project %q already exists", in.Name)
			}
			return Project{}, classifyGroups(err)
		}
		return Project{Name: in.Name, Description: in.Description}, nil
	},
}

// --- projects.get ---

type projectIn struct {
	Name string `path:"name" json:"name"`
}

// ProjectAccess is a group's access to a project, as projects.get lists it.
type ProjectAccess struct {
	Group      string `json:"group"`
	Permission string `json:"permission"`
}

// ProjectInfo is a project's fact count and sharing.
type ProjectInfo struct {
	Name  string `json:"name"`
	Facts int    `json:"facts"`
	// Config says whether the project has a config dir (its ignore
	// rules and grants live there).
	Config bool            `json:"config"`
	Grants []ProjectAccess `json:"grants"`
	// ConfigDir is the config dir's path on the server, for the MCP
	// tool's listing; never sent over HTTP.
	ConfigDir string `json:"-"`
}

var opProjectsGet = &ops.Op[projectIn, ProjectInfo]{
	Info: ops.Info{Name: "projects.get", Summary: "Fact count and sharing for one of the caller's projects.",
		Kind: ops.Read, HTTP: ops.Route{Method: "GET", Path: "/v1/projects/{name}"}},
	Run: func(_ context.Context, c ops.Caller, in projectIn) (ProjectInfo, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return ProjectInfo{}, err
		}
		scope := scopeOf(c)
		memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
		if err != nil {
			return ProjectInfo{}, classifyGroups(fmt.Errorf("open db: %w", err))
		}
		defer release()
		counts, err := memDB.Store.FactCountsByProject()
		if err != nil {
			return ProjectInfo{}, classifyGroups(fmt.Errorf("count facts: %w", err))
		}
		// Facts in no project are the default project's, as every
		// listing counts them.
		name := projects.DisplayName(in.Name)
		info := ProjectInfo{Name: name, Facts: projects.FoldCounts(counts)[name], Grants: []ProjectAccess{}}
		// A tag that cannot name a config dir has none.
		projectPath, statErr := existingProjectDir(scope.Root, name)
		if statErr == nil {
			_, statErr = os.Stat(projectPath)
		} else {
			statErr = os.ErrNotExist
		}
		if info.Facts == 0 && os.IsNotExist(statErr) {
			return ProjectInfo{}, ops.Errorf(ops.NotFound, "project %q not found", name)
		}
		if statErr == nil {
			info.Config, info.ConfigDir = true, projectPath
			if pp, err := permissions.LoadProjectPermissions(projectPath); err == nil && pp != nil {
				for _, g := range pp.Grants {
					info.Grants = append(info.Grants, ProjectAccess{Group: g.Group, Permission: g.Perms})
				}
			}
		}
		return info, nil
	},
}

// --- projects.delete ---

// ProjectDeleted is what deleting a project removed.
type ProjectDeleted struct {
	Name    string `json:"name"`
	Deleted int    `json:"deleted"`
	// RetractedFrom are the shared projects deleted facts were also in,
	// whose readers drop them.
	RetractedFrom []string `json:"retracted_from"`
	// Message says the same for people.
	Message string `json:"message"`
}

var opProjectsDelete = &ops.Op[projectIn, ProjectDeleted]{
	Info: ops.Info{Name: "projects.delete", Summary: "Permanently delete every fact in one of the caller's projects, and the project. Irreversible.",
		Kind: ops.Write, HTTP: ops.Route{Method: "DELETE", Path: "/v1/projects/{name}"}},
	Run: func(_ context.Context, c ops.Caller, in projectIn) (ProjectDeleted, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return ProjectDeleted{}, err
		}
		if projects.IsDefault(in.Name) {
			return ProjectDeleted{}, ops.Errorf(ops.Invalid, "cannot delete the default project")
		}
		deleted, retracted, err := deleteProject(scopeOf(c), in.Name)
		if err != nil {
			return ProjectDeleted{}, classifyGroups(err)
		}
		out := ProjectDeleted{Name: in.Name, Deleted: deleted, RetractedFrom: []string{}}
		for p := range retracted {
			out.RetractedFrom = append(out.RetractedFrom, p)
		}
		sort.Strings(out.RetractedFrom)
		out.Message = fmt.Sprintf("Deleted project %q (%d facts removed).", in.Name, deleted) + retractionNotes(retracted)
		return out, nil
	},
}

// --- projects.rename ---

type projectsRenameIn struct {
	From string `path:"name" json:"from"`
	To   string `json:"to"`
}

// ProjectRenamed is a project's new name and the facts retagged.
type ProjectRenamed struct {
	From    string `json:"from"`
	To      string `json:"to"`
	Renamed int64  `json:"renamed"`
}

var opProjectsRename = &ops.Op[projectsRenameIn, ProjectRenamed]{
	Info: ops.Info{Name: "projects.rename", Summary: "Rename a project tag on every fact that has it, and its config dir.",
		Kind: ops.Write, HTTP: ops.Route{Method: "PATCH", Path: "/v1/projects/{name}"}},
	Run: func(_ context.Context, c ops.Caller, in projectsRenameIn) (ProjectRenamed, error) {
		if err := needCaller(c, "requires authenticated access"); err != nil {
			return ProjectRenamed{}, err
		}
		if in.From == in.To {
			return ProjectRenamed{}, ops.Errorf(ops.Invalid, "from and to must differ")
		}
		if err := projects.ValidateProjectName(in.To); err != nil {
			return ProjectRenamed{}, ops.Wrap(ops.Invalid, err)
		}
		scope := scopeOf(c)
		memDB, path, release, err := cachedDB(llm.NewMockLLM(), scope)
		if err != nil {
			return ProjectRenamed{}, classifyGroups(fmt.Errorf("open db: %w", err))
		}
		defer release()
		defer markCacheDirty(path)
		rows, err := memDB.RenameProject(in.From, in.To)
		if err != nil {
			return ProjectRenamed{}, classifyGroups(err)
		}
		if rows > 0 {
			if err := memDB.Save(); err != nil {
				return ProjectRenamed{}, classifyGroups(fmt.Errorf("save db: %w", err))
			}
		}
		// The tag rewrite above takes any from, so a stray tag can be
		// renamed away; the config dir moves only for a tag that can
		// name one, which keeps both ends inside the caller's projects
		// dir.
		if oldPath, err := existingProjectDir(scope.Root, in.From); err == nil {
			if _, err := os.Stat(oldPath); err == nil {
				newPath := filepath.Join(scope.Root, "projects", in.To)
				if _, err := os.Stat(newPath); os.IsNotExist(err) {
					if os.Rename(oldPath, newPath) == nil {
						// The grants are named for the project, not kept
						// in its directory.
						if err := permissions.MoveProjectPermissions(oldPath, newPath); err != nil {
							return ProjectRenamed{}, err
						}
					}
				}
			}
		}
		return ProjectRenamed{From: in.From, To: in.To, Renamed: int64(rows)}, nil
	},
}
