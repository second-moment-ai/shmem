package mcpserver

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/llm"
	"github.com/second-moment-ai/shmem/internal/permissions"
	"github.com/second-moment-ai/shmem/internal/projects"
	"github.com/second-moment-ai/shmem/internal/readfact"
	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Membership wire protocol. Projects are sets of facts: a membership
// row places a fact in a project, and sharing/unsharing is adding and
// removing membership rows. These tools are the replication surface —
// sharing clients push membership changes here, and space sweeps pull
// membership rows (cursored on membership time, because sharing an OLD
// fact creates a NEW membership) plus any fact bytes they're missing.
//
// The server is the arbiter for concurrent cross-user writes: the
// membership row either exists or it doesn't, checked under the write
// lock, so a second racing writer fails loudly instead of silently
// forking history.

// MembershipFactPayload carries the fact bytes a share pushes alongside
// its membership when the target root doesn't hold the fact yet.
//
// Two identities travel with the bytes, and they are not the same thing
// (see types.Fact):
//
//   - CallerUser is the AUTHOR stamp, and it is preserved verbatim —
//     replication must not re-attribute content. It is commonly
//     device-qualified ("alice@laptop"), because that is what a client
//     stamps locally from SHMEM_CALLER_USER.
//   - OwnerUser is the CANONICAL account identity, and it is what
//     authorization is checked against. It must name the authenticated
//     pusher.
//
// The MEMBERSHIP actor is always stamped server-side from the caller's
// token: the share act itself is attributed truthfully regardless of
// what the payload claims.
type MembershipFactPayload struct {
	Content     string            `json:"content"`
	Source      string            `json:"source,omitempty"`
	Timestamp   string            `json:"timestamp,omitempty"`
	CallerUser  string            `json:"caller_user,omitempty"`
	OwnerUser   string            `json:"owner_user,omitempty"`
	CallerAgent string            `json:"caller_agent,omitempty"`
	Metadata    map[string]string `json:"metadata,omitempty"`
}

// AddMembershipSrv places a fact in a project — the share wire op,
// atomic under the write lock. When the root lacks the fact and a
// payload is supplied, the fact is inserted (project-less: its
// placement IS the membership row). Errors when the fact is absent
// with no payload, or when the membership already exists (the share
// conflict: someone else shared it first).
func AddMembershipSrv(l llm.LLM, scope RequestScope, factID, project string, payload *MembershipFactPayload) (string, error) {
	if !types.ValidFactID(factID) {
		return "", fmt.Errorf("invalid fact id %q", factID)
	}
	if projects.IsDefault(project) {
		return "", fmt.Errorf("memberships name a real project; %q is the default (absence of membership)", project)
	}
	if payload != nil {
		if strings.TrimSpace(payload.Content) == "" {
			return "", fmt.Errorf("fact payload has empty content")
		}
		if len(payload.Content) > MaxFactSize {
			return "", fmt.Errorf("fact payload too large: %d bytes (max %d)", len(payload.Content), MaxFactSize)
		}
	}
	var result string
	var placed *types.Fact // a fact this call inserted
	err := withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(l, scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)

		// A cross-user caller may only attribute a pushed fact to
		// THEMSELVES, on BOTH identity fields. They feed trust
		// decisions downstream — the nomination self-filter, and every
		// "who said this" surface — so a grantee stamping any other
		// identity, the root owner's or a third party's, would launder
		// their content into someone else's voice. (Replica
		// refcounting deliberately does NOT read these: it keys off the
		// local store.ViaKey marker precisely so it stays immune to
		// spoofed author fields.) The new-fact payload path only ever introduces the
		// pusher's own content (re-sharing an existing fact takes the
		// possession path below), so requiring the pusher's own name is
		// exactly right. Empty is normalized to the pusher, which keeps
		// older clients (which send no owner_user) working.
		//
		// Both fields are checked against the ACCOUNT identity, the
		// only spelling the server can verify. A client whose local
		// author stamp is device-qualified ("alice@laptop")
		// canonicalizes it on push and carries the original along as
		// metadata provenance. The server deliberately does NOT try to
		// reconcile the two itself: an account id may contain "@" (an
		// email), so "strip after @" would resolve
		// "dan@example.com" to "dan" and hand one account another
		// account's voice.
		if payload != nil && scope.CrossUser {
			if payload.CallerUser == "" {
				payload.CallerUser = scope.User
			} else if payload.CallerUser != scope.User {
				return fmt.Errorf("%w: a shared fact must be attributed to you (%q), not %q — if that is this machine's device-qualified author stamp, upgrade the client: it canonicalizes the author on push", permissions.ErrPermissionDenied, scope.User, payload.CallerUser)
			}
			if payload.OwnerUser == "" {
				payload.OwnerUser = scope.User
			} else if payload.OwnerUser != scope.User {
				return fmt.Errorf("%w: a shared fact must be owned by you (%q), not %q", permissions.ErrPermissionDenied, scope.User, payload.OwnerUser)
			}
		}

		fact, err := memDB.Store.Get(types.FactID(factID))
		if err != nil {
			return err
		}
		// A read never reaches another account (readfact.Shareable).
		// Sharing clients refuse one before sending it; this holds for
		// any other caller. A new fact is judged by its payload here; an
		// existing one only after the possession and ownership checks
		// below, so the refusal tells nobody but the fact's owner that
		// it is a read.
		if scope.CrossUser && fact == nil && payload != nil && !readfact.Shareable(readfact.LabelCapture(payload.Metadata, payload.Content)) {
			return errReadNotShared(factID)
		}
		if fact != nil && scope.CrossUser {
			// Proof of possession: attaching an EXISTING fact by bare
			// id would convert a write grant on one project into read
			// access over the whole root (plant a membership, then
			// get_facts through it — including facts whose ids are
			// advertised by retraction events). A cross-user attach of
			// an existing fact must present bytes matching the stored
			// content; a caller who legitimately holds the fact always
			// can.
			if payload == nil || payload.Content != fact.Content {
				return fmt.Errorf("%w: cannot attach fact %s without its content — share the fact you hold, not an id", permissions.ErrPermissionDenied, factID)
			}
			// Holding the bytes isn't enough when the fact is the
			// owner's: a reader who saw it could put back a fact the
			// owner retracted, or carry it into a space with a wider
			// audience. Only the fact's owner decides where it goes; a
			// caller attaches existing facts of their own.
			if fact.OwnerUser != scope.User {
				// Already placed here: answer with the usual conflict, so
				// a client retrying a half-finished share still reads it
				// as done (facts pushed before owner_user was stamped
				// can carry another spelling of the caller).
				if ms, merr := memDB.Store.MembershipsOf(fact.ID); merr == nil {
					for _, m := range ms {
						if m.Project == project {
							return fmt.Errorf("conflict: fact %s is already in project %q (someone shared it first — pull and re-check)", factID, project)
						}
					}
				}
				return fmt.Errorf("%w: fact %s isn't yours to share here", permissions.ErrPermissionDenied, factID)
			}
			if !readfact.Shareable(fact.Metadata) {
				return errReadNotShared(factID)
			}
		}
		if fact == nil {
			if payload == nil {
				return fmt.Errorf("fact %s not found — push the fact before its membership", factID)
			}
			ts := time.Now()
			if payload.Timestamp != "" {
				if parsed, perr := parseFlexTime(payload.Timestamp); perr == nil {
					ts = parsed
				}
			}
			// Replica marker: bytes that are someone else's fact are
			// refcounted by membership in this root. Stamped
			// server-side: the keys the server storing a fact sets
			// itself (types.ServerOnlyMetaKey: "via", and the identity
			// keys, which a sharing client never puts in metadata) are
			// dropped from the payload, as on every other write, and so
			// is the replica claim once ownFactPayload has read it.
			// Someone else's fact keeps only what may cross accounts
			// (store.TravelsEntry); the sharing client sends no more, and
			// this covers clients that predate the allowlist.
			own := ownFactPayload(scope, payload)
			meta := make(map[string]string, len(payload.Metadata)+1)
			for k, v := range payload.Metadata {
				if types.ServerOnlyMetaKey(k) || k == store.ReplicaClaimKey || (!own && !store.TravelsEntry(k, v)) {
					continue
				}
				meta[k] = v
			}
			if !own {
				meta[store.ViaKey] = store.ViaWire
			}
			// OwnerUser is set explicitly from the token rather than
			// left to insertArgs' single-player fallback (owner :=
			// caller), which would stamp the device-qualified author
			// stamp as the canonical owner on the server.
			ownerUser := payload.OwnerUser
			if ownerUser == "" {
				ownerUser = scope.User
			}
			newFact := types.Fact{
				ID:          types.FactID(factID),
				Content:     payload.Content,
				Source:      types.ParseSource(payload.Source),
				Timestamp:   ts,
				CallerUser:  payload.CallerUser,
				OwnerUser:   ownerUser,
				CallerAgent: payload.CallerAgent,
				Metadata:    meta,
			}
			if _, ierr := memDB.InsertFact(newFact); ierr != nil {
				return fmt.Errorf("insert shared fact: %w", ierr)
			}
			placed = &newFact
		}
		added, err := memDB.Store.AddMembership(types.FactID(factID), project, scope.User, time.Time{})
		if err != nil {
			return err
		}
		if !added {
			return fmt.Errorf("conflict: fact %s is already in project %q (someone shared it first — pull and re-check)", factID, project)
		}
		if err := memDB.Save(); err != nil {
			return fmt.Errorf("membership stored but failed to persist: %w", err)
		}
		result = fmt.Sprintf("Membership added: %s → %s.", factID, project)
		return nil
	})
	if err == nil && placed != nil {
		// A share event placed in another account's project is the
		// caller's act too: record it in their own root (see
		// recordForSharer), after the target's lock is released.
		recordForSharer(l, scope, *placed)
	}
	return result, err
}

// ownFactPayload reports whether an add_membership payload is the root
// owner's own fact, arriving with its first share because it had not
// been pushed yet. Such bytes are the owner's, not a replica: marking
// them would let the fact's last retraction from a space delete it from
// the owner's root. A cross-user payload is always a replica. On an
// own-root call the client says whether the fact is a replica it pulled
// from someone else's space (store.ReplicaClaimKey, set from its local
// via marker; carried in metadata so older servers accept it); the payload's
// author fields can't decide it, since a fact from another of the
// owner's devices may carry a device-qualified owner. Trusting the
// owner's claim is safe: the caller owns this root, so a wrong claim
// only affects bytes in their own root.
func ownFactPayload(scope RequestScope, payload *MembershipFactPayload) bool {
	return !scope.CrossUser && payload.Metadata[store.ReplicaClaimKey] != "true"
}

// RemoveMembershipSrv takes a fact out of a project. Errors when the
// membership doesn't exist (the unshare conflict — someone already
// retracted it). A foreign-authored fact that loses its last
// membership is deleted from this root (refcount rule); facts the
// root's owner authored are never touched by membership changes.
func RemoveMembershipSrv(l llm.LLM, scope RequestScope, factID, project string) (string, error) {
	if !types.ValidFactID(factID) {
		return "", fmt.Errorf("invalid fact id %q", factID)
	}
	var result string
	err := withWriteLockScoped(scope, func() error {
		memDB, path, release, err := cachedDB(l, scope)
		if err != nil {
			return err
		}
		defer release()
		defer markCacheDirty(path)

		// One unit: the membership and a replica's bytes go together,
		// so a failure between them can't strand a replica that no
		// retry would collect (the retry finds no membership).
		orphaned := false
		err = memDB.Store.Update(context.Background(), func(tx *store.Tx) error {
			removed, err := tx.RemoveMembership(types.FactID(factID), project)
			if err != nil {
				return err
			}
			if !removed {
				return fmt.Errorf("conflict: fact %s is not in project %q (already retracted?)", factID, project)
			}
			orphaned, err = tx.DeleteIfOrphanReplica(types.FactID(factID))
			return err
		})
		if err != nil {
			return err
		}
		suffix := ""
		if orphaned {
			suffix = " Replica lost its last membership here; bytes deleted."
		}
		if err := memDB.Save(); err != nil {
			return fmt.Errorf("membership removed but failed to persist: %w", err)
		}
		result = fmt.Sprintf("Membership removed: %s ⇸ %s.%s", factID, project, suffix)
		return nil
	})
	return result, err
}

// ListMembershipsSinceOutput is the structured response for
// list_memberships_since.
type ListMembershipsSinceOutput struct {
	Memberships []store.Membership `json:"memberships"`
	HasMore     bool               `json:"has_more"`
	NextSince   string             `json:"next_since,omitempty"`
	// ProjectTotal is how many memberships the fenced project holds
	// right now (set only when the listing names a project). A client
	// that mirrored the whole stream and holds more than this has
	// strays: memberships the project lost without a retraction event.
	ProjectTotal *int `json:"project_total,omitempty"`
}

// ListMembershipsSinceSrv returns membership rows created after a
// cutoff, oldest first. scope.Project fences cross-user callers to
// their granted project; empty project (own root only) means all.
func ListMembershipsSinceSrv(l llm.LLM, scope RequestScope, since string, limit int) (ListMembershipsSinceOutput, error) {
	var out ListMembershipsSinceOutput
	cutoff, err := parseFlexTime(since)
	if err != nil {
		return out, err
	}
	if limit <= 0 {
		limit = 1000
	}
	if limit > 5000 {
		limit = 5000
	}
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return out, err
	}
	defer release()
	// Request exactly `limit` and keep the store's full page: it
	// tie-extends past the limit to include every row sharing the
	// boundary timestamp, so re-truncating here (rows[:limit]) would
	// cut back into that tied group and permanently drop rows whose ts
	// equals the advanced cursor (the next pull's `ts > cursor` excludes
	// them forever). has_more is conservative — a full page means there
	// may be more; the worst case is one extra empty pull, never lost
	// rows.
	//
	// Read facts never reach another account (readfact.Shareable): for a
	// cross-user caller their rows are left out, and the total leaves
	// them out too, so a reader holding rows for reads from before finds
	// its copy larger than the server's and reconciles them away. Clients
	// advance their cursor from the last row they are given and stop at
	// an empty page, so a page is never returned empty while has_more is
	// set: past rows left out, the next full page is read, until rows
	// remain or the feed ends. has_more comes from the last page read;
	// NextSince from the last row returned, so it tells nobody when a
	// left-out read was placed (a client resuming there reads past the
	// left-out rows again, and still moves on).
	var kept []store.Membership
	from := cutoff
	for {
		rows, err := memDB.Store.MembershipsSince(from, limit, scope.Project)
		if err != nil {
			return out, err
		}
		out.HasMore = len(rows) >= limit
		if len(rows) > 0 {
			from = rows[len(rows)-1].TS
		}
		if scope.CrossUser {
			if rows, err = withoutReads(memDB.Store, rows); err != nil {
				return out, err
			}
		}
		kept = append(kept, rows...)
		if !out.HasMore || len(kept) > 0 {
			break
		}
	}
	out.Memberships = kept
	if len(kept) > 0 {
		out.NextSince = kept[len(kept)-1].TS.Format(time.RFC3339Nano)
	}
	// The total is checked against the client's copy once the stream is
	// read, so a reader in another account is told it on the last page
	// only. Leaving out reads makes it a scan of the project's facts,
	// which SharedMembershipCount caches until the memberships change.
	if scope.Project != "" && (!scope.CrossUser || !out.HasMore) {
		count := memDB.Store.MembershipCount
		if scope.CrossUser {
			count = memDB.Store.SharedMembershipCount
		}
		total, err := count(scope.Project)
		if err != nil {
			return out, err
		}
		out.ProjectTotal = &total
	}
	return out, nil
}

// errReadNotShared is add_membership's refusal of a read fact.
func errReadNotShared(factID string) error {
	return fmt.Errorf("%w: fact %s is a read, and reads are not shared", permissions.ErrPermissionDenied, factID)
}

// withoutReads returns rows less those whose fact is a read.
func withoutReads(st *store.FactStore, rows []store.Membership) ([]store.Membership, error) {
	if len(rows) == 0 {
		return rows, nil
	}
	ids := make([]types.FactID, len(rows))
	for i, m := range rows {
		ids[i] = m.FactID
	}
	reads, err := st.ReadFactIDs(ids)
	if err != nil || len(reads) == 0 {
		return rows, err
	}
	out := make([]store.Membership, 0, len(rows)-len(reads))
	for _, m := range rows {
		if !reads[m.FactID] {
			out = append(out, m)
		}
	}
	return out, nil
}

// GetFactsOutput is the structured response for get_facts.
type GetFactsOutput struct {
	Facts []types.Fact `json:"facts"`
}

// GetFactsSrv returns full fact rows by id. Cross-user callers are
// fenced to facts holding a membership in their granted project — a
// membership row seen in a sweep is exactly the read capability it
// grants, nothing wider.
func GetFactsSrv(l llm.LLM, scope RequestScope, factIDs []string) (GetFactsOutput, error) {
	var out GetFactsOutput
	if len(factIDs) == 0 {
		return out, fmt.Errorf("no fact IDs provided")
	}
	if len(factIDs) > 1000 {
		return out, fmt.Errorf("too many fact IDs (%d; max 1000)", len(factIDs))
	}
	memDB, _, release, err := cachedDB(l, scope)
	if err != nil {
		return out, err
	}
	defer release()

	var fence map[types.FactID]bool
	if scope.CrossUser {
		fence, err = memDB.Store.FactIDsInProjects([]string{scope.Project})
		if err != nil {
			return out, err
		}
	}
	ids := make([]types.FactID, 0, len(factIDs))
	for _, id := range factIDs {
		if !types.ValidFactID(id) {
			return out, fmt.Errorf("invalid fact id %q", id)
		}
		if fence != nil && !fence[types.FactID(id)] {
			return out, fmt.Errorf("%w: %s is not in project %q", permissions.ErrPermissionDenied, id, scope.Project)
		}
		ids = append(ids, types.FactID(id))
	}
	facts, err := memDB.Store.GetMany(ids)
	if err != nil {
		return out, err
	}
	if scope.CrossUser {
		// A read is refused as a fact outside the project is, so the
		// answer doesn't tell the reader that one is there.
		for _, f := range facts {
			if !readfact.Shareable(f.Metadata) {
				return out, fmt.Errorf("%w: %s is not in project %q", permissions.ErrPermissionDenied, f.ID, scope.Project)
			}
		}
		facts = fenceForAudience(facts, scope.Project)
	}
	out.Facts = facts
	return out, nil
}

// fenceForAudience rewrites facts read across users so the reader sees
// only what the grant covers, and returns them. Read facts are left out:
// they never reach another account (readfact.Shareable), even when a
// project they belong to is shared. Metadata is cut to audience-safe keys:
// provenance (distilled_from), sync internals (dedup_key, via), and
// other private markers stay author-side. Allowlist, not blocklist.
// Project is fenced to the granted project too: the computed value is
// the fact's OLDEST membership across ALL projects, which would
// otherwise leak the name of another (possibly private) project the
// fact also belongs to.
func fenceForAudience(facts []types.Fact, project string) []types.Fact {
	out := facts[:0]
	for _, f := range facts {
		if !readfact.Shareable(f.Metadata) {
			continue
		}
		f.Metadata = audienceMetadata(f.Metadata)
		f.DedupKey = ""
		f.Project = project
		out = append(out, f)
	}
	return out
}

// audienceMetadata filters fact metadata down to the keys a cross-user
// reader may see (store.AudienceMetadata). Everything else — provenance
// ids, replica markers, redaction trails, capture bookkeeping — is
// private to the fact's home root.
func audienceMetadata(meta map[string]string) map[string]string {
	return store.AudienceMetadata(meta)
}

// parseFlexTime parses RFC3339Nano falling back to RFC3339.
func parseFlexTime(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, fmt.Errorf("since timestamp required")
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t, err = time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Time{}, fmt.Errorf("parse since timestamp %q: %w", s, err)
		}
	}
	return t, nil
}

// addMembershipTools registers the membership wire tools on the MCP
// server. Internal sync surface — agents use the sharing tools, not
// these.
func addMembershipTools(server *mcp.Server, l llm.LLM) {
	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "add_membership",
			Description: "Internal sharing endpoint: places an existing fact in a project (a share). Used by shmem sharing clients; agents should use the sharing tools instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			FactID  string                 `json:"fact_id" jsonschema:"Fact id to place in the project"`
			Project string                 `json:"project" jsonschema:"Target project (owner/name for another user's space)"`
			Fact    *MembershipFactPayload `json:"fact,omitempty" jsonschema:"Fact bytes, supplied when the target root may not hold the fact yet"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			// A payload replicates a fact its sender stores, with the
			// metadata it was stored with, shmem's reserved keys included
			// (a read's label). Sharing clients send it only to a hosted
			// server, as sync does (see tools_replicate.go): there a write
			// into another account's root keeps only what may cross
			// accounts (store.TravelsEntry). On a local stdio server the
			// caller is an agent, to which the metadata key registry
			// applies (types.CheckClientMeta). Its author and owner are
			// stamped as add_memory stamps them, from this process's
			// identity and the client's agent label: an agent can't
			// write a fact in someone else's name. The owner is left to
			// the store, which takes the author as it does for
			// add_memory.
			if input.Fact != nil && stdioTransport.Load() {
				checked, err := types.CheckClientMeta(input.Fact.Metadata)
				if err != nil {
					return nil, nil, fmt.Errorf("fact: %w", err)
				}
				input.Fact.Metadata = checked
				id := callerFromRequest(request)
				input.Fact.CallerUser, input.Fact.CallerAgent, input.Fact.OwnerUser = id.User, id.Agent, ""
			}
			result, err := AddMembershipSrv(l, scope, input.FactID, scope.Project, input.Fact)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "remove_membership",
			Description: "Internal sharing endpoint: takes a fact out of a project (an unshare). Used by shmem sharing clients; agents should use the sharing tools instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			FactID  string `json:"fact_id" jsonschema:"Fact id to remove from the project"`
			Project string `json:"project" jsonschema:"Project (owner/name for another user's space)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermWrite); err != nil {
				return nil, nil, err
			}
			result, err := RemoveMembershipSrv(l, scope, input.FactID, scope.Project)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: result}},
			}, nil, nil
		},
	)

	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "list_memberships_since",
			Annotations: annReadOnly,
			Description: "Internal sync endpoint: returns membership rows created after a timestamp, oldest first. Space sweeps cursor on membership time (sharing an old fact creates a new membership). Agents should not call this directly.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			Since   string `json:"since" jsonschema:"RFC3339 timestamp; return memberships strictly after this. RFC3339 only, unlike other time arguments: a sync cursor must be exact"`
			Limit   int    `json:"limit,omitempty" jsonschema:"Max rows to return (default 1000, max 5000)"`
			Project string `json:"project,omitempty" jsonschema:"Project fence (owner/name for another user's space); empty = all own projects"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			out, err := ListMembershipsSinceSrv(l, scope, input.Since, input.Limit)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content:           []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Returned %d memberships since %s (has_more=%v).", len(out.Memberships), input.Since, out.HasMore)}},
			}, nil, nil
		},
	)

	mcp.AddTool(server,
		&mcp.Tool{
			Name:        "get_facts",
			Annotations: annReadOnly,
			Description: "Internal sync endpoint: returns full fact rows by id, fenced to the caller's granted project for cross-user reads. Agents should use recall_memory instead.",
		},
		func(_ context.Context, request *mcp.CallToolRequest, input struct {
			FactIDs []string `json:"fact_ids" jsonschema:"Fact ids to fetch"`
			Project string   `json:"project,omitempty" jsonschema:"Project fence (owner/name for another user's space)"`
		}) (*mcp.CallToolResult, any, error) {
			scope := scopeFromRequest(request)
			scope.Project = input.Project
			if err := checkPermission(&scope, permissions.PermRead); err != nil {
				return nil, nil, err
			}
			syncBeforeRead(scope)
			out, err := GetFactsSrv(l, scope, input.FactIDs)
			if err != nil {
				return nil, nil, err
			}
			return &mcp.CallToolResult{
				StructuredContent: out,
				Content:           []mcp.Content{&mcp.TextContent{Text: fmt.Sprintf("Returned %d facts.", len(out.Facts))}},
			}, nil, nil
		},
	)
}
