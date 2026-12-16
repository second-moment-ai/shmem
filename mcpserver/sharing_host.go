package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/sharestatus"
	"github.com/second-moment-ai/shmem/internal/sharing"
	"github.com/second-moment-ai/shmem/internal/staging"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// The sharing workspace (staging.db, share-rules.yml, the private
// shares.db ledger) lives in the account's root on the server, so one
// sharing engine serves every account and the CLI, the agent tools and
// an MCP-only client all reach the same rules, nominations and ledger.
// A local caller's sharing calls are relayed to their remote (see
// forwardSharing).

// errServerSharingOff is returned to authenticated callers when the
// server's operator has not enabled sharing.
var errServerSharingOff = errors.New("sharing is not enabled on this server (its operator sets SHMEM_SHARING=on)")

// sharingWorkspace is where one sharing tool call works.
type sharingWorkspace struct {
	Scope RequestScope
	Pub   sharing.Publisher
}

// Root is the workspace's shmem root.
func (w sharingWorkspace) Root() string { return w.Pub.Root }

// DBPath is the workspace's unified fact store.
func (w sharingWorkspace) DBPath() string { return w.Pub.DBPath }

// sharingWorkspaceFor resolves the workspace for a sharing tool call,
// refusing when sharing is off for the caller.
func sharingWorkspaceFor(request *mcp.CallToolRequest) (sharingWorkspace, error) {
	return workspaceForScope(scopeFromRequest(request), callerFromRequest(request).Agent)
}

// workspaceForScope is sharingWorkspaceFor for a caller's unresolved
// scope and agent label.
func workspaceForScope(scope RequestScope, agent string) (sharingWorkspace, error) {
	if scope.User == "" {
		return sharingWorkspace{}, staging.ErrNoServer
	}
	if staging.SharingDisabled() {
		return sharingWorkspace{}, errServerSharingOff
	}
	if !staging.AccountSharingEnabled(rootOf(scope)) {
		return sharingWorkspace{}, staging.ErrAccountSharingOff
	}
	return accountWorkspace(scope, agent)
}

// SetSharingResult is set_sharing's structured result: the account's
// setting after the call, and whether the call changed what was recorded.
type SetSharingResult struct {
	Enabled bool `json:"enabled"`
	Changed bool `json:"changed"`
}

// setSharing records an account's sharing setting, or with ifUnset
// only when the account has none yet. Turning sharing off is always
// recorded: an opt-out must hold even while the operator has sharing
// off, or it would lapse when they turn it back on.
// Every change is logged with who made it: the file keeps only the
// latest setting and the one before.
func setSharing(scope RequestScope, agent string, enabled, ifUnset bool) (SetSharingResult, error) {
	root := rootOf(scope)
	cur, set := staging.AccountSharing(root)
	if ifUnset && set {
		if cur && staging.SharingDisabled() {
			return SetSharingResult{}, errServerSharingOff // on for the account, but not here
		}
		return SetSharingResult{Enabled: cur}, nil
	}
	if enabled && staging.SharingDisabled() {
		return SetSharingResult{}, errServerSharingOff
	}
	if err := staging.SetAccountSharing(root, enabled); err != nil {
		return SetSharingResult{}, err
	}
	was := onOff(cur)
	if !set {
		was = "unset (default " + was + ")"
	}
	via := ""
	if ifUnset {
		via = ", carried over (if_unset)"
	}
	log.Printf("shmem: sharing for %s set %s (was %s) by agent %q%s", scope.User, onOff(enabled), was, agent, via)
	return SetSharingResult{Enabled: enabled, Changed: true}, nil
}

func onOff(on bool) string {
	if on {
		return "on"
	}
	return "off"
}

// rootOf is the data root of an account's own (unresolved) scope. A
// caller with no root of its own (a keys.json entry without one, or the
// single SHMEM_API_KEY account) uses the server's, as its facts do.
func rootOf(scope RequestScope) string {
	if scope.Root == "" {
		return projects.GetShmemRoot()
	}
	return scope.Root
}

// accountWorkspace is an account's sharing workspace on this server,
// whether or not the account has opted in.
func accountWorkspace(scope RequestScope, agent string) (sharingWorkspace, error) {
	scope.Owner = scope.User
	dbPath, err := GetDBPathScoped(scope)
	if err != nil {
		return sharingWorkspace{}, err
	}
	ws := sharingWorkspace{Scope: scope, Pub: sharing.Publisher{
		Root:       rootOf(scope),
		DBPath:     dbPath,
		ActorUser:  scope.User,
		ActorAgent: agent,
		Account:    scope.User,
		Host:       serverHost{scope: scope},
	}}
	fixReadNominations(ws)
	return ws, nil
}

// refixReadNominations runs the reads pass again for ws, which an import
// or a return to review reopened (staging.ImportPending, staging.Restage):
// now, or on a later call if a scan is running.
func refixReadNominations(ws sharingWorkspace) {
	readNominationsFixed.Delete(ws.Root())
	fixReadNominations(ws)
}

// readNominationsFixed holds the roots whose staging this process has
// seen through staging.FixReadNominations.
var readNominationsFixed sync.Map

// fixReadNominations takes reads out of the account's nominations staged
// before reads were left out of them, once, before anything lists,
// shares or scans them: every sharing call, sweep and replay gets its
// workspace here. The pass records itself done in staging.db; this only
// spares later calls in the process from opening it to check. Best
// effort: a pass that fails or finds a scan running is tried again on
// the next call, and sharing refuses a read whatever it missed.
func fixReadNominations(ws sharingWorkspace) {
	root := ws.Root()
	if _, done := readNominationsFixed.Load(root); done {
		return
	}
	pub := ws.Pub
	pub.ActorAgent = "shmem-upgrade"
	fix, err := staging.FixReadNominations(pub)
	if err != nil {
		log.Printf("shmem: taking reads out of %s's nominations: %v", ws.Scope.User, err)
		return
	}
	if fix.Changed() {
		log.Printf("shmem: took reads out of %s's nominations: %d trimmed, %d discarded, %d merged, %d to be rewritten by the next scan",
			ws.Scope.User, len(fix.Trimmed), len(fix.Discarded), len(fix.Merged), len(fix.Rewrite))
	}
	if fix.Warning != "" {
		log.Printf("shmem: taking reads out of %s's nominations: %s", ws.Scope.User, fix.Warning)
	}
	if fix.Done {
		readNominationsFixed.Store(root, true)
	}
}

// accountRoot is the caller's own root, which a cross-user request's
// scope no longer names once permission resolution has pointed it at the
// owner's.
func accountRoot(scope RequestScope) string {
	if !scope.CrossUser {
		return rootOf(scope)
	}
	if reg := userRegistry.Load(); reg != nil {
		if root := reg.LookupRoot(scope.User); root != "" {
			return root
		}
	}
	// An account with no root of its own (a keys.json entry without
	// one) is served from the server's root, as rootOf does.
	return projects.GetShmemRoot()
}

// serverHost is the sharing.Host for an account's Publisher: the same
// writes the add_membership / remove_membership wire tools make, called
// in-process, with the same permission checks and write locks.
type serverHost struct {
	scope RequestScope
}

func (h serverHost) InsertFact(f types.Fact) error {
	return withWriteLockScoped(h.scope, func() error {
		memDB, path, release, err := cachedDB(llm.NewMockLLM(), h.scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)
		if _, err := memDB.InsertFact(f); err != nil {
			return err
		}
		return memDB.Save()
	})
}

func (h serverHost) AddMembership(factID types.FactID, project string, f *types.Fact) error {
	scope := h.scope
	scope.Project = project
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		return err
	}
	var payload *MembershipFactPayload
	if f != nil {
		payload = h.payload(*f, scope.CrossUser)
	}
	_, err := AddMembershipSrv(llm.NewMockLLM(), scope, string(factID), scope.Project, payload)
	return err
}

func (h serverHost) RemoveMembership(factID types.FactID, project string) error {
	scope := h.scope
	scope.Project = project
	if err := checkPermission(&scope, permissions.PermWrite); err != nil {
		return err
	}
	_, err := RemoveMembershipSrv(llm.NewMockLLM(), scope, string(factID), scope.Project)
	return err
}

// payload renders a fact as add_membership's payload. Into another
// account's root, a fact this account owns is attributed to the account
// (as a client's push canonicalizes it), keeping a device-qualified
// author stamp as provenance; anything else keeps its author, and the
// target's self-attribution check refuses it.
func (h serverHost) payload(f types.Fact, crossUser bool) *MembershipFactPayload {
	meta := make(map[string]string, len(f.Metadata))
	for k, v := range f.Metadata {
		if k != store.ViaKey {
			meta[k] = v
		}
	}
	callerUser, ownerUser := f.CallerUser, f.OwnerUser
	if f.Metadata[store.ViaKey] != "" {
		// Bytes this root holds as someone else's replica.
		meta[store.ReplicaClaimKey] = "true"
	} else if crossUser && (ownerUser == h.scope.User || (ownerUser == "" && callerUser == h.scope.User)) {
		if callerUser != h.scope.User && callerUser != "" {
			if _, ok := meta[store.AuthorStampKey]; !ok {
				meta[store.AuthorStampKey] = callerUser
			}
		}
		callerUser, ownerUser = h.scope.User, h.scope.User
	}
	p := &MembershipFactPayload{
		Content:     f.Content,
		Source:      string(f.Source),
		CallerUser:  callerUser,
		OwnerUser:   ownerUser,
		CallerAgent: f.CallerAgent,
	}
	if !f.Timestamp.IsZero() {
		p.Timestamp = f.Timestamp.Format(time.RFC3339Nano)
	}
	if len(meta) > 0 {
		p.Metadata = meta
	}
	return p
}

func (h serverHost) HasMembership(factID types.FactID, project string) (bool, error) {
	scope := h.scope
	scope.Project = project
	if err := checkPermission(&scope, permissions.PermRead); err != nil {
		return false, err
	}
	memDB, _, release, err := cachedDB(llm.NewMockLLM(), scope)
	if err != nil {
		return false, err
	}
	defer release()
	ms, err := memDB.Store.MembershipsOf(factID)
	if err != nil {
		return false, err
	}
	for _, m := range ms {
		if m.Project == scope.Project {
			return true, nil
		}
	}
	return false, nil
}

// RosterConn answers roster lookups from the server's own grants and
// groups, for the account's share checks.
func (h serverHost) RosterConn() sharing.RosterConn {
	return serverRosterConn{scope: h.scope}
}

func (h serverHost) SharedProjects() ([]string, bool) {
	grants, complete, err := sharedProjectGrantsFor(h.scope.User)
	if err != nil {
		return nil, false
	}
	seen := map[string]bool{}
	var refs []string
	for _, g := range grants {
		if !seen[g.Ref] {
			seen[g.Ref] = true
			refs = append(refs, g.Ref)
		}
	}
	sort.Strings(refs)
	return refs, complete
}

// sharedGrant is one grant of another account's project to a group the
// caller owns or belongs to.
type sharedGrant struct {
	Ref   string // owner/name
	Group string
	Perms string
}

// sharedProjectGrantsFor lists the grants that let user reach other
// accounts' projects. complete is false when some projects couldn't be
// read.
func sharedProjectGrantsFor(user string) (grants []sharedGrant, complete bool, err error) {
	reg := userRegistry.Load()
	if reg == nil {
		return nil, false, fmt.Errorf("permissions not configured on this server")
	}
	owned, member, _, err := permissions.ListGroupsForUser(serverRoot, user)
	if err != nil {
		return nil, false, err
	}
	groups := append(owned, member...)
	if len(groups) == 0 {
		return nil, true, nil
	}
	grants, unreadable := sharedProjectGrants(reg, user, groups)
	return grants, unreadable == 0, nil
}

// serverRosterConn answers sharestatus's roster lookups in-process, for
// an account on this server.
type serverRosterConn struct {
	scope RequestScope
}

func (c serverRosterConn) ProjectGroups(_ context.Context, project string) ([]string, error) {
	if err := projects.ValidateProjectName(project); err != nil {
		return nil, err
	}
	pp, err := permissions.LoadProjectPermissions(filepath.Join(c.scope.Root, "projects", project))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	if pp != nil {
		for _, g := range pp.Grants {
			out = append(out, g.Group)
		}
	}
	return out, nil
}

func (c serverRosterConn) SharedProjectGroups(context.Context) (map[string][]string, bool, error) {
	grants, complete, err := sharedProjectGrantsFor(c.scope.User)
	if err != nil {
		return nil, false, err
	}
	out := map[string][]string{}
	for _, g := range grants {
		out[g.Ref] = append(out[g.Ref], g.Group)
	}
	return out, complete, nil
}

func (c serverRosterConn) GroupMembers(_ context.Context, group string) ([]string, error) {
	members, _, err := permissions.GetGroupMembers(serverRoot, c.scope.User, group)
	return members, err
}

func (c serverRosterConn) Close() error { return nil }

// shareStatusFor computes share_status for a workspace.
func shareStatusFor(ws sharingWorkspace) (sharestatus.Summary, error) {
	you := []string{ws.Scope.User}
	roster := sharestatus.NewRosterConn(you, serverRosterConn{scope: ws.Scope})
	defer roster.Close()
	return sharestatus.LoadFor(ws.Pub, you, roster)
}
