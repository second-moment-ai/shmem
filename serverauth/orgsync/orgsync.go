// Package orgsync lets a build of shmem-mcp tell an identity provider
// about an invitation to one of the server's organizations.
//
// The server keeps its own record of organizations, members and
// invitations, and that record is what it authorizes against. On a
// server where only invited people can sign in at all, an invitation
// recorded here is not enough: the invitee also needs the provider to
// let them in. A Directory sends the provider's own invitation for that.
// The standard build has none, and its record is the only one.
package orgsync

import "context"

// Directory sends an identity provider's invitation. Implementations
// must be safe for concurrent use.
type Directory interface {
	// Invite asks the provider to invite email, so the person can sign
	// in to this server and find the invitation to the organization
	// named orgName waiting. inviter is the inviting admin's email when
	// known. The server calls it only for an address that is not an
	// account yet, after recording its own invitation, which stands
	// whatever Invite returns: an error is shown to the admin.
	Invite(ctx context.Context, email, orgName, inviter string) error
}
