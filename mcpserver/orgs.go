package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync/atomic"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/orgs"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/serverauth"
	"github.com/second-moment-ai/shmem/serverauth/orgsync"
)

// Organizations on a multi-user server. Every account belongs to one
// (internal/orgs): the default, unless another lists it. Sharing stays
// inside an organization, which holds because a project is only ever
// shared with groups and a group's members are all in its organization
// (internal/permissions). An organization also owns projects of its
// own, kept in a data root beside the accounts' and reached exactly as
// another account's project is: as "<slug>/<name>".

var (
	orgStoreP atomic.Pointer[orgs.Store]
	// multiOrg lets accounts create organizations beside the default
	// one. The standard build leaves it off. See SetMultiOrg.
	multiOrg atomic.Bool
	// orgDirectory sends an identity provider's invitation alongside
	// the server's own. See SetOrgDirectory.
	orgDirectory atomic.Pointer[orgsync.Directory]
)

// SetMultiOrg lets accounts on this server create organizations beside
// its default one. Call before NewHTTPHandler.
func SetMultiOrg(on bool) { multiOrg.Store(on) }

// SetOrgDirectory has an invitation to an organization also sent by an
// identity provider (see orgsync.Directory). Call before NewHTTPHandler.
func SetOrgDirectory(d orgsync.Directory) {
	if d == nil {
		orgDirectory.Store(nil)
		return
	}
	orgDirectory.Store(&d)
}

func orgDir() orgsync.Directory {
	if p := orgDirectory.Load(); p != nil {
		return *p
	}
	return nil
}

// orgStore is the server's organizations, or nil on a server with no
// accounts of its own (a local STDIO server).
func orgStore() *orgs.Store { return orgStoreP.Load() }

// useOrgs points the server at root's organizations.
func useOrgs(root string) {
	if root == "" {
		orgStoreP.Store(nil)
		permissions.SetOrgs(nil)
		return
	}
	s := orgs.Open(root)
	orgStoreP.Store(s)
	permissions.SetOrgs(orgResolver{s})
}

// orgResolver answers internal/permissions' questions from the store.
type orgResolver struct{ s *orgs.Store }

func (r orgResolver) OrgOf(account string) (string, bool) {
	slug, role, err := r.s.OrgOf(account)
	if err != nil {
		// Unreadable records must not widen access: an account in no
		// organization matches no group's.
		log.Printf("orgs: %v", err)
		return "", false
	}
	return slug, role == orgs.RoleAdmin
}

func (r orgResolver) IsOrg(name string) bool { return r.s.IsOrg(name) }

func (r orgResolver) Admins(slug string) []string {
	o, err := r.s.Get(slug)
	if err != nil {
		return nil
	}
	return o.Admins()
}

// errNoOrgs is what organization tools answer on a server without
// accounts.
var errNoOrgs = fmt.Errorf("organizations need a multi-user server")

// callerOrg resolves the caller's organization and role.
func callerOrg(scope RequestScope) (s *orgs.Store, slug string, role orgs.Role, err error) {
	if scope.User == "" {
		return nil, "", "", fmt.Errorf("organizations require authenticated access")
	}
	s = orgStore()
	if s == nil {
		return nil, "", "", errNoOrgs
	}
	slug, role, err = s.OrgOf(scope.User)
	return s, slug, role, err
}

// accountEmails returns the emails account signs in with, from the
// account database. An invitation is addressed to an email, and an
// account's id is not always one.
func accountEmails(account string) []string {
	db := accountNames.Load()
	if db == nil {
		return nil
	}
	all, err := db.All()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range all {
		if a.User == account && a.Email != "" {
			out = append(out, a.Email)
		}
	}
	return out
}

// knownAccounts lists every account the server's auth providers know.
func knownAccounts() []string {
	reg := userRegistry.Load()
	if reg == nil {
		return nil
	}
	out := reg.AllUsers()
	sort.Strings(out)
	return out
}

func isAccount(name string) bool {
	reg := userRegistry.Load()
	return reg != nil && reg.LookupRoot(name) != ""
}

// moveBlockers says why account cannot change organization yet: it
// still shares groups with people in the one it would leave. Empty
// means it can.
func moveBlockers(account string) (string, error) {
	memberOf, ownedShared, err := permissions.GroupsHolding(serverRoot, account)
	if err != nil {
		return "", err
	}
	if len(memberOf) == 0 && len(ownedShared) == 0 {
		return "", nil
	}
	var parts []string
	if len(memberOf) > 0 {
		parts = append(parts, "leave "+strings.Join(memberOf, ", ")+" (leave_group, or shmem admin group leave <group>)")
	}
	if len(ownedShared) > 0 {
		parts = append(parts, "remove everyone else from "+strings.Join(ownedShared, ", ")+" (remove_from_group, or shmem admin group remove <group> <user>), or delete it")
	}
	return "groups do not span organizations, so first " + strings.Join(parts, "; and "), nil
}

// syncIDPOrg keeps an account's organization in step with what its
// identity provider says, for organizations mapped to one there
// (orgs.Org.IDPOrg). The provider is the authority for those: a token
// carrying a mapped organization places its account in it, and a
// member whose token no longer carries it has been removed there, so
// is removed here. Organizations with no mapping are untouched, as is
// any caller whose token is of a kind that carries no claim.
func syncIDPOrg(id serverauth.Identity) {
	s := orgStore()
	if s == nil || id.User == "" || !id.IDPOrgKnown {
		return
	}
	cur, _, err := s.OrgOf(id.User)
	if err != nil {
		return
	}
	want, mapped := s.ByIDPOrg(id.IDPOrg)
	if mapped && want == cur {
		return
	}
	curOrg, err := s.Get(cur)
	if err != nil {
		return
	}
	def, _ := s.Default()
	switch {
	case mapped && cur == def:
		// Joining from the default organization: its groups hold people
		// who are not coming along.
		if why, err := moveBlockers(id.User); err != nil || why != "" {
			log.Printf("orgs: %s signed in to %s but stays in %s: %s %v", id.User, want, cur, why, err)
			return
		}
		if _, err := s.Place(want, id.User); err != nil {
			log.Printf("orgs: place %s in %s: %v", id.User, want, err)
		}
	case curOrg.IDPOrg != "":
		// A member of a provider-managed organization whose token does
		// not carry it: the provider removed them, or signed them in to
		// another.
		dest := def
		if mapped {
			dest = want
		}
		// Checked before anything is cut: an organization's last admin
		// stays, with their groups, until the operator names another.
		if err := s.CanLeave(id.User); err != nil {
			log.Printf("orgs: %s is no longer in %s at the identity provider, but stays: %v", id.User, cur, err)
			return
		}
		if _, err := permissions.StripAccount(serverRoot, id.User); err != nil {
			log.Printf("orgs: strip %s: %v", id.User, err)
			return
		}
		if _, err := s.Place(dest, id.User); err != nil {
			log.Printf("orgs: move %s from %s to %s: %v", id.User, cur, dest, err)
			return
		}
		revokeGrantsOf(s, cur, id.User)
		log.Printf("orgs: %s is no longer in %s at the identity provider; moved to %s", id.User, cur, dest)
	}
}

// orgPlacement runs syncIDPOrg before each tool call, so a call is
// always authorized against the organization the caller's sign-in
// names.
func orgPlacement(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method == "tools/call" && req != nil {
			if extra := req.GetExtra(); extra != nil && extra.TokenInfo != nil {
				syncIDPOrg(serverauth.IdentityFromTokenInfo(extra.TokenInfo))
			}
		}
		return next(ctx, method, req)
	}
}

// ownerRoot resolves the name before the slash of a project reference
// to a data root: an organization's, or an account's.
func ownerRoot(owner string) (root string, isOrg bool) {
	if s := orgStore(); s != nil && s.IsOrg(owner) {
		return s.Root(owner), true
	}
	if reg := userRegistry.Load(); reg != nil {
		return reg.LookupRoot(owner), false
	}
	return "", false
}

// orgProjectPath is where an organization's project keeps its config
// and permissions.
func orgProjectPath(s *orgs.Store, slug, name string) string {
	return filepath.Join(s.Root(slug), "projects", name)
}

// orgProjectGrants lists the organization projects user can reach, one
// entry per grant that reaches them. An admin reaches every project,
// through the organization's built-in admins group.
func orgProjectGrants(user string) (grants []sharedGrant, unreadable int) {
	s := orgStore()
	if s == nil {
		return nil, 0
	}
	slug, role, err := s.OrgOf(user)
	if err != nil {
		return nil, 1
	}
	dir := filepath.Join(s.Root(slug), "projects")
	entries, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return nil, 0
	}
	if err != nil {
		log.Printf("orgs: read %s's projects: %v", slug, err)
		return nil, 1
	}
	for _, entry := range entries {
		if !entry.IsDir() || projects.ValidateProjectName(entry.Name()) != nil {
			continue
		}
		ref := slug + "/" + entry.Name()
		pp, err := permissions.LoadProjectPermissions(filepath.Join(dir, entry.Name()))
		if err != nil {
			log.Printf("orgs: %s: %v", ref, err)
			unreadable++
			continue
		}
		if role == orgs.RoleAdmin {
			grants = append(grants, sharedGrant{Ref: ref, Group: slug + "/" + permissions.AdminsGroupName, Perms: permissions.PermRW})
			continue
		}
		if pp == nil {
			continue
		}
		reached := false
		for _, g := range pp.Grants {
			if in, err := permissions.IsGroupMember(serverRoot, user, g.Group); err == nil && in {
				grants = append(grants, sharedGrant{Ref: ref, Group: g.Group, Perms: g.Perms})
				reached = true
			}
		}
		if reached {
			// The admins read it too. A client works out who can see a
			// space from the groups listed for it, so a member's listing
			// names the admins group as well: leaving it out would
			// understate the audience of what they share there.
			grants = append(grants, sharedGrant{Ref: ref, Group: slug + "/" + permissions.AdminsGroupName, Perms: permissions.PermRW, Others: true})
		}
	}
	return grants, unreadable
}

// orgProjectsSection is the part of list_projects that names the
// organization projects the caller can reach, after their own.
func orgProjectsSection(scope RequestScope) string {
	if scope.User == "" {
		return ""
	}
	grants, _ := orgProjectGrants(scope.User)
	if len(grants) == 0 {
		return ""
	}
	perms := map[string]string{}
	var refs []string
	for _, g := range grants {
		if g.Others {
			continue
		}
		if _, ok := perms[g.Ref]; !ok {
			refs = append(refs, g.Ref)
		}
		if perms[g.Ref] != permissions.PermRW {
			perms[g.Ref] = g.Perms
		}
	}
	sort.Strings(refs)
	var b strings.Builder
	b.WriteString("\n\nOrganization projects you can reach:")
	for _, ref := range refs {
		fmt.Fprintf(&b, "\n  %s (%s)", ref, perms[ref])
	}
	return b.String()
}

// followRedirect rewrites scope.Project when it names a project that
// has moved into an organization (transfer_project). own also follows
// a bare name of the caller's: a share aimed at a project the caller
// moved lands where it lives now. Reads and captures under a bare name
// never follow, since the caller's own project of that name is still
// theirs to write privately.
func followRedirect(scope *RequestScope, own bool) {
	s := orgStore()
	if s == nil || scope.User == "" || scope.Project == "" {
		return
	}
	key := scope.Project
	if !strings.Contains(key, "/") {
		if !own {
			return
		}
		key = scope.User + "/" + key
	}
	if to, ok := s.Redirect(key); ok {
		scope.Project = to
	}
}

// orgRetractAllowed enforces who may take a fact out of an
// organization's project: its admins, and the member who put it there.
// Facts outlive their sharer's membership, so only an admin can remove
// what someone else shared.
func orgRetractAllowed(scope RequestScope, actors func() (map[string]string, error), factIDs []string) error {
	if scope.Org == "" || scope.OrgAdmin {
		return nil
	}
	byFact, err := actors()
	if err != nil {
		return err
	}
	for _, id := range factIDs {
		if actor, ok := byFact[id]; ok && actor != scope.User {
			return fmt.Errorf("%w: %s was shared into %s/%s by %s; only they or an admin of %s can remove it", permissions.ErrPermissionDenied, id, scope.Org, scope.Project, actor, scope.Org)
		}
	}
	return nil
}

// --- invitation notices ---

// noticeState is what an account has already been told about, kept in
// its own root so a notice is delivered once.
type noticeState struct {
	Told []string `json:"told"`
}

func noticePath(root string) string { return filepath.Join(root, "invite-notices.json") }

// pendingInvitations lists what is waiting on the account: invitations
// to organizations and to groups.
func pendingInvitations(user string) (orgInvites []orgs.PendingInvite, groups []string) {
	if s := orgStore(); s != nil {
		ids := append([]string{user}, accountEmails(user)...)
		orgInvites, _ = s.InvitesFor(ids...)
	}
	if serverRoot != "" {
		_, _, groups, _ = permissions.ListGroupsForUser(serverRoot, user)
	}
	return orgInvites, groups
}

// takeInviteNotices returns the invitations the account has not been
// told about yet, worded for an agent to relay, and records them as
// told. Invitations no longer pending are forgotten, so a second
// invitation to the same place is announced again.
func takeInviteNotices(scope RequestScope) []string {
	if scope.User == "" || orgStore() == nil {
		return nil
	}
	root := accountRoot(scope)
	if root == "" {
		return nil
	}
	orgInvites, groups := pendingInvitations(scope.User)
	pending := map[string]string{}
	for _, inv := range orgInvites {
		by := ""
		if inv.By != "" {
			by = " by " + inv.By
		}
		// Keyed by when it was sent, so a second invitation to the same
		// organization is news again.
		pending[fmt.Sprintf("org:%s:%d", inv.Org, inv.At.Unix())] = fmt.Sprintf("You were invited%s to join the organization %q (%s) as %s. Joining moves this account out of its current organization. Accept with accept_org_invitation (CLI: shmem org accept %s) or turn it down with decline_org_invitation.", by, inv.Name, inv.Org, inv.Role, inv.Org)
	}
	for _, g := range groups {
		pending["group:"+g] = fmt.Sprintf("You were invited to the group %s. Accept with accept_invitation (CLI: shmem admin group accept %s) or turn it down with leave_group.", g, g)
	}

	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	var st noticeState
	if data, err := os.ReadFile(noticePath(root)); err == nil {
		_ = json.Unmarshal(data, &st)
	}
	told := map[string]bool{}
	var keep []string
	for _, k := range st.Told {
		if _, still := pending[k]; still {
			told[k] = true
			keep = append(keep, k)
		}
	}
	var keys []string
	for k := range pending {
		if !told[k] {
			keys = append(keys, k)
		}
	}
	if len(keys) == 0 && len(keep) == len(st.Told) {
		return nil
	}
	sort.Strings(keys)
	var out []string
	for _, k := range keys {
		out = append(out, pending[k])
		keep = append(keep, k)
	}
	data, _ := json.Marshal(noticeState{Told: keep})
	if err := os.MkdirAll(root, 0700); err == nil {
		tmp := noticePath(root) + ".tmp"
		if os.WriteFile(tmp, data, 0600) == nil {
			_ = os.Rename(tmp, noticePath(root))
		}
	}
	return out
}

// forgetGroupNotice makes the next invitation of account to group news
// again: without it, someone invited, answered and invited once more
// would not hear of the second, since a group invitation carries no
// date to tell the two apart.
func forgetGroupNotice(account, group string) {
	root, isOrg := ownerRoot(account)
	if root == "" || isOrg {
		return
	}
	deliveryMu.Lock()
	defer deliveryMu.Unlock()
	var st noticeState
	data, err := os.ReadFile(noticePath(root))
	if err != nil || json.Unmarshal(data, &st) != nil {
		return
	}
	var keep []string
	for _, k := range st.Told {
		if k != "group:"+group {
			keep = append(keep, k)
		}
	}
	if len(keep) == len(st.Told) {
		return
	}
	data, _ = json.Marshal(noticeState{Told: keep})
	tmp := noticePath(root) + ".tmp"
	if os.WriteFile(tmp, data, 0600) == nil {
		_ = os.Rename(tmp, noticePath(root))
	}
}

// inviteNoticeTools are the calls an agent makes for the user to see:
// an invitation is announced on one of these, never on the sync and
// sharing wire calls, whose results no agent reads.
var inviteNoticeTools = map[string]bool{
	"ask_memory": true, "recall_memory": true, "get_stats": true, "list_projects": true,
	"current_project": true, "whoami": true, "list_groups": true, "share_status": true,
	"session_digest": true, "list_shared_projects": false,
}

// appendInviteNotice ends an authenticated caller's tool answer with
// the invitations they have not heard about. A local server's agent
// hears through share_updates instead (see registerShareUpdatesTool).
func appendInviteNotice(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		res, err := next(ctx, method, req)
		if err != nil || method != "tools/call" || req == nil {
			return res, err
		}
		r, ok := res.(*mcp.CallToolResult)
		if !ok || r == nil || r.IsError {
			return res, err
		}
		call, ok := req.(*mcp.CallToolRequest)
		if !ok || call.Params == nil || !inviteNoticeTools[call.Params.Name] {
			return res, err
		}
		if notices := takeInviteNotices(scopeFromRequest(call)); len(notices) > 0 {
			r.Content = append(r.Content, &mcp.TextContent{Text: "[shmem: NOTICE for the user (tell them at a natural pause): " + strings.Join(notices, " ") + "]"})
		}
		return res, err
	}
}
