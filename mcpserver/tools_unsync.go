package mcpserver

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// ProjectCountsOutput is list_project_counts' structured answer: how
// many memories each of the caller's projects holds on this server
// ("default" for facts in no project), share events left out.
type ProjectCountsOutput struct {
	Counts map[string]int `json:"counts"`
}

// UnsyncProjectOutput is unsync_project's structured answer.
type UnsyncProjectOutput struct {
	Project string `json:"project"`
	DryRun  bool   `json:"dry_run"`
	// Deleted is how many facts were only in the project: deleted from
	// the account, and from the account's other machines.
	Deleted int `json:"deleted"`
	// Kept is how many were also in other projects: they left this one
	// and stay on the account in those.
	Kept int `json:"kept"`
	// Others is how many memories other accounts wrote into the project
	// (through a grant, while it was shared). They aren't the caller's
	// to take off the account, so they stay in it there.
	Others int `json:"others,omitempty"`
	// SharedWith names the groups the project is shared with. A shared
	// project is refused: it is unshared first.
	SharedWith []string `json:"shared_with,omitempty"`
}

// addUnsyncTools registers the tools a client uses to compare its
// projects with the account and to take one off the account.
func addUnsyncTools(server *mcp.Server) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "list_project_counts",
			Annotations: annReadOnly,
			Description: "Internal sync endpoint: how many memories each of your projects holds on this server, for comparing with a machine's own. Agents should use list_projects instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			out, err := projectCountsSrv(scope)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content:           []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("%d project(s).", len(out.Counts))}},
			}, nil, nil
		},
	)

	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "unsync_project",
			Annotations: annDestructive,
			Description: "Take a project off your account, keeping it on the machine that asks: memories only in the project are deleted from the account and your other machines, and memories also in other projects just leave this one. " +
				"Refused while the project is shared; unshare it first. Clients call it from `shmem admin project unsync`, which keeps this machine's copy; an agent should run that command rather than call this tool, which by itself leaves the asking machine's copies to be deleted by the next pull.\n\n" +
				"Args:\n    name: Project name (\"default\" for memories in no project)\n    dry_run: Only count what would change, and report sharing\n    also_mine: Other owner names your own older memories carry (a machine's author stamp), so they count as yours",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Name     string   `json:"name" jsonschema:"Project name (default for memories in no project)"`
			DryRun   bool     `json:"dry_run,omitempty" jsonschema:"Only count what would change, and report sharing"`
			AlsoMine []string `json:"also_mine,omitempty" jsonschema:"Other owner names your own older memories carry (a machine's author stamp), so they count as yours"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			if scope.User == "" {
				return nil, nil, fmt.Errorf("requires authenticated access")
			}
			out, err := unsyncProjectSrv(scope, input.Name, input.DryRun, input.AlsoMine...)
			if err != nil {
				return nil, nil, err
			}
			verb := "Unsynced"
			if out.DryRun {
				verb = "Would unsync"
			}
			text := fmt.Sprintf("%s project %q: %d deleted from the account, %d kept in other projects.", verb, out.Project, out.Deleted, out.Kept)
			if len(out.SharedWith) > 0 {
				text += " Shared with " + strings.Join(out.SharedWith, ", ") + "."
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content:           []mcp.Content{&mcp.TextContent{Text: text}},
			}, nil, nil
		},
	)
}

// grantsDir is where a project's grants live in the scope's root: the
// default project's too, as share_project keeps them
// (sharedProjectDir leaves the default project out).
func grantsDir(scope RequestScope, project string) string {
	if project == projects.DefaultProject && scope.Root != "" {
		return filepath.Join(scope.Root, "projects", projects.DefaultProject)
	}
	return sharedProjectDir(scope, project)
}

// projectCountsSrv is list_project_counts.
func projectCountsSrv(scope RequestScope) (ProjectCountsOutput, error) {
	memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
	if err != nil {
		return ProjectCountsOutput{}, fmt.Errorf("open db: %w", err)
	}
	defer release()
	counts, err := memDB.Store.FactCountsByProject()
	if err != nil {
		return ProjectCountsOutput{}, fmt.Errorf("count facts: %w", err)
	}
	out := ProjectCountsOutput{Counts: map[string]int{}}
	for p, n := range counts {
		if p == "" {
			p = projects.DefaultProject
		}
		if n > 0 {
			out.Counts[p] += n
		}
	}
	return out, nil
}

// unsyncProjectSrv is unsync_project: the caller's own memories in the
// project leave it on this root. A memory in no other project is
// deleted, and a delete event tells the caller's other machines to
// drop it; one also in other projects only leaves this one, and an
// unsync event tells the other machines to take it out of the project
// too. Share events, replicas, and memories other accounts wrote into
// the root are left alone. The machine that asked keeps its copies: it marked
// the project local-only first, and skips both kinds of event for it.
//
// A memory is the caller's when its owner is the caller's account, or
// empty, or one of alsoMine: the author stamps the caller's machines
// wrote under before the server stamped owners from the token. Naming a
// stamp only reaches bytes in the caller's own root, which they could
// delete anyway, so the claim needs no check.
func unsyncProjectSrv(scope RequestScope, name string, dryRun bool, alsoMine ...string) (UnsyncProjectOutput, error) {
	out := UnsyncProjectOutput{Project: name, DryRun: dryRun}
	isDefault := name == "" || name == projects.DefaultProject
	if isDefault {
		out.Project = projects.DefaultProject
	} else if err := projects.ValidTag(name); err != nil {
		return out, err
	}
	if dir := grantsDir(scope, out.Project); dir != "" {
		if pp, err := permissions.LoadProjectPermissions(dir); err == nil && pp != nil {
			for _, g := range pp.Grants {
				out.SharedWith = append(out.SharedWith, g.Group)
			}
		}
	}
	if !dryRun && len(out.SharedWith) > 0 {
		return out, fmt.Errorf("project %q is shared with %s; unshare it first (shmem admin project unshare %s)", name, strings.Join(out.SharedWith, ", "), name)
	}

	err := withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(llm.NewMockLLM(), scope)
		if err != nil {
			return fmt.Errorf("open db: %w", err)
		}
		defer release()

		var candidates []types.FactID
		if isDefault {
			candidates, err = memDB.Store.FactIDsWithoutMembership()
		} else {
			var in map[types.FactID]bool
			in, err = memDB.Store.FactIDsInProjects([]string{name})
			for id := range in {
				candidates = append(candidates, id)
			}
		}
		if err != nil {
			return fmt.Errorf("list facts: %w", err)
		}
		var toDelete, toUnplace []types.FactID
		for _, id := range candidates {
			f, err := memDB.Store.Get(id)
			if err != nil || f == nil || f.Metadata["kind"] == "share-event" || f.Metadata[store.ViaKey] != "" {
				continue
			}
			if f.OwnerUser != "" && f.OwnerUser != scope.User && !slices.Contains(alsoMine, f.OwnerUser) {
				out.Others++
				continue
			}
			others := 0
			if !isDefault {
				ms, err := memDB.Store.MembershipsOf(id)
				if err != nil {
					return fmt.Errorf("read memberships: %w", err)
				}
				for _, m := range ms {
					if m.Project != name {
						others++
					}
				}
			}
			if others == 0 {
				toDelete = append(toDelete, id)
			} else {
				toUnplace = append(toUnplace, id)
			}
		}
		if dryRun {
			out.Deleted, out.Kept = len(toDelete), len(toUnplace)
			return nil
		}
		defer markCacheDirty(path)

		var unplaced []string
		var delErr error
		for _, id := range toUnplace {
			ok, err := memDB.Store.RemoveMembership(id, name)
			if err != nil {
				// Stop, but still tell the other machines about what
				// already left (below): a re-run won't see those again.
				delErr = fmt.Errorf("take %s out of %s: %w", id, name, err)
				toDelete = nil
				break
			}
			if ok {
				unplaced = append(unplaced, string(id))
			}
		}
		done := map[types.FactID]bool{}
		for _, id := range toDelete {
			ok, err := deleteFact(memDB, id)
			if err != nil {
				delErr = fmt.Errorf("delete %s: %w", id, err)
				break
			}
			if ok {
				done[id] = true
			}
		}
		out.Deleted, out.Kept = len(done), len(unplaced)
		// Whatever changed is told to the other machines, even after a
		// failed delete, so they converge on what the root holds.
		for _, ev := range sharing.UnsyncEventFacts(retractionActor(scope), out.Project, unplaced) {
			if _, err := memDB.InsertFact(ev); err != nil && delErr == nil {
				delErr = fmt.Errorf("record the unsync for your other machines: %w", err)
			}
		}
		if err := publishOwnDeletes(memDB, scope, toDelete, done); err != nil && delErr == nil {
			delErr = fmt.Errorf("facts deleted, but %w — your other machines keep their copies", err)
		}
		if len(done) > 0 || len(unplaced) > 0 {
			if err := memDB.Save(); err != nil {
				return fmt.Errorf("save db: %w", err)
			}
		}
		if delErr != nil {
			return delErr
		}
		// The project is off the account: its config dir goes too (it
		// holds no grants: a shared project was refused above), unless
		// memory others wrote is still in it.
		if dir := sharedProjectDir(scope, name); dir != "" && out.Others == 0 {
			_ = os.RemoveAll(dir)
		}
		return nil
	})
	return out, err
}
