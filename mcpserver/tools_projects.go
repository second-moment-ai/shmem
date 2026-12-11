package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/account"
	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/types"
)

// addProjectTools registers the "where am I, who am I" surface — the tools a
// client calls to orient itself before reading or writing.
func addProjectTools(server *mcp.Server, l llm.LLM) {
	// list_projects
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "list_projects",
			Annotations: annReadOnly,
			Description: "Use when the user wants to see available memory projects or switch between them.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			result, err := ListAllProjects(scope)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// current_project
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "current_project",
			Annotations: annReadOnly,
			Description: "Use to check which memory project is active for this session.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			result, err := CurrentProjectScoped(scope)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// whoami
	//
	// The account identity a token authenticates as. Without this a
	// client cannot tell whether its local author identity
	// (SHMEM_CALLER_USER, routinely device-qualified) matches the
	// account the server authorizes against — a mismatch that used to
	// surface only as a permission denial on the final write of a
	// share. Deliberately returns the identity ONLY: the data root is a
	// server-side path and no client has business knowing it.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "whoami",
			Annotations: annReadOnly,
			Description: "Use to check which account identity your token authenticates as on this server. Returns the canonical account name that owns your facts and is checked when you share. On a local server, it reports where this machine stands: the account it is signed in to (first line), or that it isn't signed in.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				if account, err := localWhoami(scope); account != "" || err != nil {
					if err != nil {
						return nil, nil, err
					}
					return &mcp.CallToolResult{
						Content: []mcp.Content{&mcp.TextContent{Text: account}},
					}, nil, nil
				}
				return nil, nil, fmt.Errorf("no authenticated identity on this request (unauthenticated server?)")
			}
			a, err := opAccountGet.Run(context.Background(), callerOf(request), struct{}{})
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: a.Account}},
			}, nil, nil
		},
	)

}

// addProjectAdminTools registers project lifecycle: create, delete, rename,
// inspect. Split from addProjectTools only to preserve the original
// registration order, which interleaved these after the group tools.
func addProjectAdminTools(server *mcp.Server, l llm.LLM) {
	// create_project
	//
	// Registers a project tag for the caller by creating a config
	// directory under <scope.Root>/projects/<name>/. Mirrors the local
	// projects.CreateProject's minimum: directory + acknowledgement.
	// Fact storage lives in <scope.Root>/db; this dir exists only to
	// host per-tag .shmemignore rules and as a registration signal.
	//
	// A local caller's project goes where the CLI's `shmem admin project
	// create` puts it: on the remote when there is one (relayed like a
	// sharing tool, since sharing a project needs it there, then
	// mirrored locally), else in the local projects dir.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "create_project",
			Annotations: annAdditive,
			Description: "Use to register a project tag, e.g. before sharing it. Creates a config dir for per-tag .shmemignore rules; on a local server signed in to a remote, the project is created on the remote too.\n\nArgs:\n    name: Project name\n    description: Optional description",
		},
		func(ctx context.Context, request *mcp.CallToolRequest, input struct {
			Name        string `json:"name" jsonschema:"Project name"`
			Description string `json:"description,omitempty" jsonschema:"Optional description"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" && localSyncEnabled.Load() {
				if _, ok := forwardRemote(); !ok {
					return createLocalProject(input.Name, input.Description)
				}
			}
			if res, forwarded, err := forwardSharing(ctx, request); forwarded {
				return res, nil, err
			}
			if err := projects.ValidateProjectName(input.Name); err != nil {
				return nil, nil, err
			}
			projectPath := filepath.Join(scope.Root, "projects", input.Name)
			if err := os.MkdirAll(filepath.Dir(projectPath), 0700); err != nil {
				return nil, nil, fmt.Errorf("create projects dir: %w", err)
			}
			if err := os.Mkdir(projectPath, 0700); err != nil {
				if os.IsExist(err) {
					return nil, nil, fmt.Errorf("project %q already exists", input.Name)
				}
				return nil, nil, err
			}
			msg := fmt.Sprintf("Created project %q.", input.Name)
			if input.Description != "" {
				msg += " (" + input.Description + ")"
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: msg}},
			}, nil, nil
		},
	)

	// delete_project
	//
	// Permanently removes every fact tagged with the project from the
	// caller's data root, then removes the project's config dir.
	// Mirrors `shmem admin project delete` semantics: irreversible,
	// "default" is protected. The CLIENT owns any tty confirmation
	// prompt before calling this tool — the server can't drive one.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "delete_project",
			Annotations: annDestructive,
			Description: "Use on multi-user servers to permanently delete every fact tagged with a project from your data. Irreversible.\n\nArgs:\n    name: Project name",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Name string `json:"name" jsonschema:"Project name"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			if projects.IsDefault(input.Name) {
				return nil, nil, fmt.Errorf("cannot delete the default project")
			}
			result, err := deleteProjectSrv(scope, input.Name)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	// rename_project
	//
	// UPDATEs every matching fact in the caller's data root and renames
	// the project's config dir to match. Tag-rewrite only — fact IDs
	// and timestamps stay the same.
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "rename_project",
			Annotations: annAdditive,
			Description: "Use on multi-user servers to rename a project tag — UPDATEs every matching fact in your data.\n\nArgs:\n    from: Existing project name\n    to: New project name",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			From string `json:"from" jsonschema:"Existing project name"`
			To   string `json:"to" jsonschema:"New project name"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			if input.From == input.To {
				return nil, nil, fmt.Errorf("from and to must differ")
			}
			if err := projects.ValidateProjectName(input.To); err != nil {
				return nil, nil, err
			}
			memDB, path, release, err := cachedDB(llm.NewMockLLM(), scope)
			if err != nil {
				return nil, nil, fmt.Errorf("open db: %w", err)
			}
			defer release()
			defer markCacheDirty(path)
			rows, err := memDB.RenameProject(input.From, input.To)
			if err != nil {
				return nil, nil, err
			}
			if rows > 0 {
				if err := memDB.Save(); err != nil {
					return nil, nil, fmt.Errorf("save db: %w", err)
				}
			}
			// The tag rewrite above takes any from, so a stray tag can be
			// renamed away; the config dir moves only for a tag that can
			// name one, which keeps both ends inside the caller's projects
			// dir.
			if oldPath, err := existingProjectDir(scope.Root, input.From); err == nil {
				if _, err := os.Stat(oldPath); err == nil {
					newPath := filepath.Join(scope.Root, "projects", input.To)
					if _, err := os.Stat(newPath); os.IsNotExist(err) {
						_ = os.Rename(oldPath, newPath)
					}
				}
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Renamed %d fact(s): %q → %q.", rows, input.From, input.To)}},
			}, nil, nil
		},
	)

	// project_info
	//
	// Fact count, config-dir presence, and any sharing info for one
	// project in the caller's data root. Read-only; errors if the
	// project has no facts AND no config dir (so a typo doesn't show
	// up as a real-looking empty entry).
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "project_info",
			Annotations: annReadOnly,
			Description: "Use on multi-user servers to see fact count and sharing info for one of your projects.\n\nArgs:\n    name: Project name",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Name string `json:"name" jsonschema:"Project name"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
			if err != nil {
				return nil, nil, fmt.Errorf("open db: %w", err)
			}
			defer release()
			counts, err := memDB.Store.FactCountsByProject()
			if err != nil {
				return nil, nil, fmt.Errorf("count facts: %w", err)
			}
			// Facts in no project are the default project's, as every
			// listing counts them.
			name := projects.DisplayName(input.Name)
			factCount := projects.FoldCounts(counts)[name]
			// A tag that cannot name a config dir has none.
			projectPath, statErr := existingProjectDir(scope.Root, name)
			if statErr == nil {
				_, statErr = os.Stat(projectPath)
			} else {
				statErr = os.ErrNotExist
			}
			if factCount == 0 && os.IsNotExist(statErr) {
				return nil, nil, fmt.Errorf("project %q not found", name)
			}
			var b strings.Builder
			fmt.Fprintf(&b, "Project: %s\n", name)
			fmt.Fprintf(&b, "  facts: %d\n", factCount)
			if statErr == nil {
				fmt.Fprintf(&b, "  config dir: %s\n", projectPath)
				if pp, err := permissions.LoadProjectPermissions(projectPath); err == nil && pp != nil {
					for _, g := range pp.Grants {
						fmt.Fprintf(&b, "  shared: group=%s perms=%s\n", g.Group, g.Perms)
					}
				}
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: strings.TrimRight(b.String(), "\n")}},
			}, nil, nil
		},
	)
}

// createLocalProject is create_project on a local server with no
// remote: the project goes in the local projects dir, as the CLI's
// does.
func createLocalProject(name, description string) (*mcp.CallToolResult, any, error) {
	if _, err := projects.CreateProject(name, description); err != nil {
		return nil, nil, err
	}
	msg := fmt.Sprintf("Created project %q.", name)
	if description != "" {
		msg += " (" + description + ")"
	}
	return &mcp.CallToolResult{
		Content: []mcp.Content{&mcp.TextContent{Text: msg}},
	}, nil, nil
}

// deleteProjectSrv is delete_project: every fact in the project is
// deleted from the caller's root, then the project's config dir. A
// deleted fact that also sits in another shared project is retracted
// from it, so that project's subscribers drop their copies, and the
// caller's other machines get delete events for every deleted fact.
// The project itself gets no event: removing its config dir removes
// its grants, and subscribers drop a space they can no longer list.
func deleteProjectSrv(scope RequestScope, name string) (string, error) {
	if name == "" || name == "." || strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") {
		return "", fmt.Errorf("invalid project name %q", name)
	}
	var result string
	err := withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(llm.NewMockLLM(), scope)
		if err != nil {
			return fmt.Errorf("open db: %w", err)
		}
		defer release()
		defer markCacheDirty(path)
		inProject, err := memDB.Store.FactIDsInProjects([]string{name})
		if err != nil {
			return fmt.Errorf("list facts: %w", err)
		}
		ids := make([]types.FactID, 0, len(inProject))
		for id := range inProject {
			ids = append(ids, id)
		}
		plan, err := planRetractions(memDB, scope, ids, func(p string) bool { return p != name })
		if err != nil {
			return err
		}
		// Deleted one by one (as DeleteByProject does) so a failure
		// part-way still knows which ids went: only those are retracted.
		deleted := 0
		done := map[types.FactID]bool{}
		var delErr error
		for _, id := range ids {
			ok, err := deleteFact(memDB, id)
			if err != nil {
				delErr = fmt.Errorf("delete facts: delete %s: %w", id, err)
				break
			}
			if ok {
				done[id] = true
				deleted++
			}
		}
		retracted, _, perr := publishRetractions(memDB, scope, plan, done)
		if delErr == nil && perr != nil {
			delErr = fmt.Errorf("facts deleted, but %w — readers drop them on their next full sync", perr)
		}
		if oerr := publishOwnDeletes(memDB, scope, ids, done); delErr == nil && oerr != nil {
			delErr = fmt.Errorf("facts deleted, but %w — your other machines keep their copies", oerr)
		}
		if deleted > 0 || len(retracted) > 0 {
			if err := memDB.Save(); err != nil {
				return fmt.Errorf("save db: %w", err)
			}
		}
		if delErr != nil {
			return delErr
		}
		projectPath := filepath.Join(scope.Root, "projects", name)
		_ = os.RemoveAll(projectPath) // best-effort; main signal is the fact-delete count
		result = fmt.Sprintf("Deleted project %q (%d facts removed).", name, deleted) + retractionNotes(retracted)
		return nil
	})
	return result, err
}

// localWhoami answers whoami for a local server's own request, which
// carries no token: where this machine stands with an account, as
// `shmem status` shows it, read from local state. Signed in with a
// known account, the first line is that account alone. Empty for any
// other request, so a hosted or unauthenticated HTTP server never
// reports its host machine's account to a caller.
func localWhoami(scope RequestScope) (string, error) {
	if !localSyncEnabled.Load() || scope.User != "" || scope.Root != "" {
		return "", nil
	}
	st := account.Load()
	line := st.Line(time.Now())
	switch {
	case st.Kind == account.SignedIn && st.Account != "":
		return st.Account + "\n" + line, nil
	case st.Kind == account.SignedIn:
		return line + "\n(This server hasn't learned the account's name yet; `shmem whoami` in a terminal asks the server.)", nil
	}
	return line, nil
}
