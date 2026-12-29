package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/ignoresync"
	"github.com/second-moment-ai/shmem/internal/login"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/remotedb"
	scopemode "github.com/second-moment-ai/shmem/internal/scope"
	"github.com/second-moment-ai/shmem/internal/shareclient"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/sync"
	"github.com/second-moment-ai/shmem/internal/timearg"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Sharing needs a server: it is how what one shares reaches anyone else.
// So the sharing workspace lives on the server, in the account's root,
// and a local shmem-mcp (an agent host's STDIO server) relays its
// sharing tools to the user's remote, which runs them. With no remote,
// they say sharing needs one.

// forwardBudget bounds one relayed sharing call, including the push of
// queued writes that precedes it.
const forwardBudget = 2 * time.Minute

// addSharingTool registers a sharing tool: an authenticated caller's call
// runs here, on their account's workspace; a local caller's is relayed
// to the remote (see forwardSharing).
func addSharingTool[In any](server *mcp.Server, t *mcp.Tool, h mcp.ToolHandlerFor[In, any]) {
	mcp.AddTool(server, t, func(ctx context.Context, request *mcp.CallToolRequest, input In) (*mcp.CallToolResult, any, error) {
		if res, forwarded, err := forwardSharing(ctx, request); forwarded {
			return res, nil, err
		}
		return h(ctx, request, input)
	})
}

// forwardRemote is the remote a local caller's sharing calls go to;
// swapped in tests.
var forwardRemote = shareclient.Remote

// projectArgs names, per relayed tool, the argument that names one of
// the caller's own projects for it to write to (or to share).
var projectArgs = map[string]string{
	"share_facts":         "to",
	"retarget_nomination": "to",
	"unshare_facts":       "from",
	"share_project":       "project",
	"create_project":      "name",
}

// localOnlyTarget is the project a relayed call would write to on the
// account when that project is local-only here ("" otherwise): relaying
// it would put the project back on the account, against the local-only
// mark (projects.SetLocalOnly). Another account's space ("owner/name")
// is never local-only.
func localOnlyTarget(tool string, args map[string]any) string {
	key, ok := projectArgs[tool]
	if !ok {
		return ""
	}
	p, _ := args[key].(string)
	if p == "" || strings.Contains(p, "/") || !scopemode.StaysLocal(p) {
		return ""
	}
	return p
}

// forwardSharing relays a local caller's sharing call to the remote with
// the caller's arguments, after pushing writes still queued here (a fact
// to share must reach the server first). forwarded is false for an
// authenticated caller, whose call runs on this server.
func forwardSharing(ctx context.Context, request *mcp.CallToolRequest) (_ *mcp.CallToolResult, forwarded bool, _ error) {
	if scopeFromRequest(request).User != "" {
		return nil, false, nil
	}
	// Only the STDIO server's own user is relayed with the user's stored
	// credential. A caller with no identity on an HTTP server (one run
	// without auth) is not that user.
	if !localSyncEnabled.Load() {
		return nil, true, staging.ErrNoServer
	}
	r, ok := forwardRemote()
	if !ok {
		return nil, true, staging.ErrNoServer
	}
	ctx, cancel := context.WithTimeout(ctx, forwardBudget)
	defer cancel()
	withLocalSync(func(s *sync.SyncedMemoryDB) { _, _ = s.FlushPending(ctx) })

	args := map[string]any{}
	if request.Params != nil && len(request.Params.Arguments) > 0 {
		if err := json.Unmarshal(request.Params.Arguments, &args); err != nil {
			return nil, true, err
		}
	}
	// A fact link names its fact: resolve it here, so a server that
	// predates links reads the id.
	if ref, ok := args["fact_id"].(string); ok {
		args["fact_id"] = types.FactIDFromRef(ref)
	}
	if err := relaySince(request.Params.Name, args, time.Now()); err != nil {
		return nil, true, err
	}
	if p := localOnlyTarget(request.Params.Name, args); p != "" {
		return nil, true, fmt.Errorf("%q is local-only on this machine: its memory stays here, and %s would put it on your account. To sync the project first: shmem admin project sync %s", p, request.Params.Name, p)
	}
	if request.Params.Name == "distill_facts" && args["project"] == nil {
		// The server has no current directory: distill this one's
		// project, as a local distillation did.
		if cur := projects.GetCurrentProject(); !projects.IsDefault(cur) {
			args["project"] = cur
		}
	}
	conn, err := remotedb.New(ctx, remotedb.Config{URL: r.URL, Bearer: r.Bearer(), ClientName: callerFromRequest(request).Agent})
	if err != nil {
		return nil, true, err
	}
	defer conn.Close()
	if request.Params.Name == "share_project" {
		ensureRemoteProject(ctx, conn, args)
	}
	if err := syncIgnoreFirst(ctx, request.Params.Name, r.URL, conn); err != nil {
		return nil, true, err
	}
	res, err := conn.CallToolResult(ctx, request.Params.Name, args)
	if err == nil && !res.IsError {
		mirrorLocally(request.Params.Name, args)
	}
	return res, true, err
}

// syncIgnoreFirst sends this machine's .shmemignore edits to the remote
// before a relayed call it filters with its copy of them, as the CLI
// does before the same calls: share_facts, and scan_shares, whose
// share-mode rules share, fail closed when an edit can't be sent;
// share_show only previews, so it goes ahead.
func syncIgnoreFirst(ctx context.Context, tool, url string, conn *remotedb.RemoteMemoryDB) error {
	switch tool {
	case "share_facts", "scan_shares", "share_show":
	default:
		return nil
	}
	_, err := ignoresync.BeforeShareWith(ctx, projects.GetShmemRoot(), ignoresync.ServerKey(url), login.HostOf(url),
		ignoresync.RemoteServer{Call: conn.CallToolStructured})
	if tool == "share_show" {
		return nil
	}
	return err
}

// ensureRemoteProject creates on the remote a project that exists only
// here, before a relayed share_project needs it there: one created
// before this store had a remote, whose facts sync up but whose
// registration never did. The CLI's share path does the same
// (sharing.Publisher.ensureOwnProject). An existing project, or any
// other failure, is left for share_project itself to report.
func ensureRemoteProject(ctx context.Context, conn *remotedb.RemoteMemoryDB, args map[string]any) {
	name, _ := args["project"].(string)
	if projects.IsDefault(name) || !projects.ProjectExists(name) {
		return
	}
	create := map[string]any{"name": name}
	if info, err := projects.GetProjectInfo(name); err == nil && info.Description != "" {
		create["description"] = info.Description
	}
	_, _ = conn.CallToolResult(ctx, "create_project", create)
}

// mirrorLocally keeps the local copies of server state in step after a
// relayed call succeeds, as the CLI does after the same calls.
func mirrorLocally(tool string, args map[string]any) {
	str := func(k string) string { v, _ := args[k].(string); return v }
	project := projects.DisplayName(str("project"))
	switch tool {
	case "set_sharing":
		enabled, _ := args["enabled"].(bool)
		shareclient.SetCachedSharing(enabled) // the hooks fetch updates from now on
	case "create_project":
		// the local config dir is what list_projects and per-tag
		// .shmemignore rules read
		_, _ = projects.CreateProject(str("name"), str("description"))
	case "share_project":
		// the grant mirror is what status, scoping and retraction read
		projects.MirrorGrant(project, str("group"), str("permission"), os.Getenv("SHMEM_CALLER_USER"))
	case "unshare_project":
		projects.RemoveGrantMirror(project, str("group"))
	case "delete_group":
		// the server dropped the group's grants with it
		group := str("group")
		projects.RemoveGroupGrantMirrors(group, permissions.OwnGroup(os.Getenv("SHMEM_CALLER_USER"), group))
	}
}

// relaySince rewrites a relayed sharing call's since into a form every
// server version reads the same way, so a remote older than the shared
// time parser neither drops the value nor reads it in its own zone.
// distill_facts there reads only a window, so it gets one in seconds;
// scan_shares and share_log get an RFC3339 time. A bad value fails here,
// before the call. "all" (scan_shares' full replay) passes through.
func relaySince(tool string, args map[string]any, now time.Time) error {
	v, ok := args["since"].(string)
	if !ok || v == "" || (tool == "scan_shares" && v == "all") {
		return nil
	}
	switch tool {
	case "distill_facts", "scan_shares", "share_log":
	default:
		return nil
	}
	t, err := timearg.Parse(v, now, time.UTC)
	if err != nil {
		if tool == "scan_shares" {
			return fmt.Errorf("since: %w, or \"all\"", err)
		}
		return fmt.Errorf("since: %w", err)
	}
	if tool == "distill_facts" {
		if t.After(now) {
			return fmt.Errorf("since: %q is in the future", v)
		}
		args["since"] = fmt.Sprintf("%ds", int64(now.Sub(t).Seconds())+1)
		return nil
	}
	args["since"] = t.UTC().Format(time.RFC3339)
	return nil
}
