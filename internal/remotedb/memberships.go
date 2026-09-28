package remotedb

import (
	"context"
	"fmt"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/second-moment-ai/shmem/internal/store"
	"github.com/second-moment-ai/shmem/internal/types"
)

// Membership wire client. Sharing is moving membership rows: a share
// pushes the fact (if the target root lacks it) then add_membership; an
// unshare is remove_membership. Space sweeps pull membership rows
// (cursored on membership time) via ListMembershipsSince, fetching any
// missing fact bytes with GetFacts.

// AddMembership places a fact in a (possibly cross-user) project on the
// remote — the share wire op. fact, when non-nil, carries the fact
// bytes so a root that lacks the fact stores it atomically with the
// membership (the fact's author is preserved; the membership actor is
// stamped server-side from the caller's token). The server rejects the
// call loudly when the membership already exists — the caller lost a
// share race and should pull.
func (r *RemoteMemoryDB) AddMembership(ctx context.Context, factID types.FactID, project string, fact *types.Fact) error {
	args := map[string]any{
		"fact_id": string(factID),
		"project": project,
	}
	if fact != nil {
		// The server requires self-attribution against the ACCOUNT
		// identity on both caller_user and owner_user. A local author
		// stamp is routinely device-qualified, so OUR OWN facts are
		// canonicalized here with the original kept as provenance
		// metadata. Facts we did not author — replicas of someone
		// else's — pass through untouched; see canonicalAuthor.
		account, _ := r.Account(ctx)
		callerUser, ownerUser, meta := canonicalAuthor(account, r.authorStamp, fact, cleanClientMetadata(fact.Metadata))

		payload := map[string]any{
			"content":     fact.Content,
			"source":      string(fact.Source),
			"caller_user": callerUser,
		}
		if ownerUser != "" {
			payload["owner_user"] = ownerUser
		}
		if !fact.Timestamp.IsZero() {
			payload["timestamp"] = fact.Timestamp.Format(time.RFC3339Nano)
		}
		if fact.CallerAgent != "" {
			payload["caller_agent"] = fact.CallerAgent
		}
		// Tell the server whether these bytes are someone else's (a
		// replica this machine pulled), so it refcounts them — and
		// never refcounts our own fact out of our root. In metadata, not
		// a new field: older servers reject unknown payload fields.
		if fact.Metadata[store.ViaKey] != "" {
			if meta == nil {
				meta = map[string]string{}
			}
			meta[store.ReplicaClaimKey] = "true"
		}
		if len(meta) > 0 {
			payload["metadata"] = meta
		}
		args["fact"] = payload
	}
	_, err := r.CallTool(ctx, "add_membership", args)
	return err
}

// RemoveMembership takes a fact out of a project on the remote. The
// server rejects the call loudly when the membership is already gone —
// someone else retracted first.
func (r *RemoteMemoryDB) RemoveMembership(ctx context.Context, factID types.FactID, project string) error {
	_, err := r.CallTool(ctx, "remove_membership", map[string]any{
		"fact_id": string(factID),
		"project": project,
	})
	return err
}

// ListMembershipsSince pulls membership rows created after cutoff,
// oldest first. project fences the listing (owner/name for another
// user's space; empty = all own projects). hasMore signals pagination.
func (r *RemoteMemoryDB) ListMembershipsSince(ctx context.Context, since time.Time, limit int, project string) (rows []store.Membership, hasMore bool, err error) {
	page, err := r.ListMembershipsPage(ctx, since, limit, project)
	return page.Memberships, page.HasMore, err
}

// MembershipPage is one page of list_memberships_since.
type MembershipPage struct {
	Memberships []store.Membership
	HasMore     bool
	// ProjectTotal is the project's current membership count, or -1
	// when the server does not report it (older servers).
	ProjectTotal int
}

// ListMembershipsPage is ListMembershipsSince plus the project's
// current membership count, when the server reports one.
func (r *RemoteMemoryDB) ListMembershipsPage(ctx context.Context, since time.Time, limit int, project string) (MembershipPage, error) {
	page := MembershipPage{ProjectTotal: -1}
	if r == nil || r.session == nil {
		return page, fmt.Errorf("remotedb: ListMembershipsSince on closed session")
	}
	if since.IsZero() {
		return page, fmt.Errorf("remotedb: ListMembershipsSince needs a non-zero cutoff (pass time.Unix(0,0) for 'everything')")
	}
	args := map[string]any{"since": since.Format(time.RFC3339Nano)}
	if limit > 0 {
		args["limit"] = limit
	}
	if project != "" {
		args["project"] = project
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: "list_memberships_since", Arguments: args})
	if err != nil {
		return page, fmt.Errorf("remotedb: list_memberships_since: %w", err)
	}
	if result.IsError {
		return page, fmt.Errorf("remotedb: list_memberships_since returned error: %s", extractText(result))
	}
	var out struct {
		Memberships  []store.Membership `json:"memberships"`
		HasMore      bool               `json:"has_more"`
		ProjectTotal *int               `json:"project_total"`
	}
	if err := decodeStructured(result.StructuredContent, &out); err != nil {
		return page, fmt.Errorf("remotedb: decode list_memberships_since response: %w", err)
	}
	page.Memberships, page.HasMore = out.Memberships, out.HasMore
	if out.ProjectTotal != nil {
		page.ProjectTotal = *out.ProjectTotal
	}
	return page, nil
}

// GetFacts fetches full fact rows by id, fenced server-side to the
// caller's granted project for cross-user reads.
func (r *RemoteMemoryDB) GetFacts(ctx context.Context, ids []types.FactID, project string) ([]types.Fact, error) {
	if r == nil || r.session == nil {
		return nil, fmt.Errorf("remotedb: GetFacts on closed session")
	}
	if len(ids) == 0 {
		return nil, nil
	}
	strIDs := make([]string, len(ids))
	for i, id := range ids {
		strIDs[i] = string(id)
	}
	args := map[string]any{"fact_ids": strIDs}
	if project != "" {
		args["project"] = project
	}
	result, err := r.session.CallTool(ctx, &mcp.CallToolParams{Name: "get_facts", Arguments: args})
	if err != nil {
		return nil, fmt.Errorf("remotedb: get_facts: %w", err)
	}
	if result.IsError {
		return nil, fmt.Errorf("remotedb: get_facts returned error: %s", extractText(result))
	}
	var out struct {
		Facts []types.Fact `json:"facts"`
	}
	if err := decodeStructured(result.StructuredContent, &out); err != nil {
		return nil, fmt.Errorf("remotedb: decode get_facts response: %w", err)
	}
	return out.Facts, nil
}
