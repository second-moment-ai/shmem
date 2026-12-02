# Organizations

Every account on a multi-user shmem server belongs to one organization.
An organization is the boundary sharing stays inside, and it can own
projects and groups that do not depend on any one member's account.

A server nobody set up organizations on has exactly one, its **default
organization**, holding every account. Nothing changes for such a
server: everyone on it can share with everyone else, as before.

## What an organization is

- **A slug and a name.** The slug (`acme`) stands before the slash in
  the names of the organization's projects and groups: `acme/eng-memory`.
- **Members with roles.** A member is an `admin` or a `member`. Admins
  invite and remove people, change roles and settings, and manage the
  organization's projects and groups.
- **A sharing boundary.** A group's members are all in one organization,
  and a project is only ever shared with groups, so nothing shared
  reaches another organization. This is checked when someone is invited
  to a group and again when they accept.

An account is in one organization at a time. Its private memory and its
own projects belong to the account, not the organization: admins cannot
read them, and they stay with the account when it leaves.

## The default organization

The default organization lists no members. An account is in it unless
another organization lists the account. It differs from the others in
three ways:

- Nobody is invited to it, leaves it, or is removed from it. To take
  someone off the server, remove their account at the identity provider
  or from `keys.json`.
- It starts with no admin. The server's operator names one (see
  [Operating organizations](#operating-organizations)).
- Only its admins see who its members are, since on a public server they
  are strangers to each other. Any member sees who its admins are.

## Creating and joining

A build of the server decides whether accounts may create organizations
beside the default one. The standard open-source build serves a single
organization; `shmem org` says which kind of server you are on.

```bash
shmem org                          # your organization, role, and invitations waiting
shmem org create acme --name "Acme Inc"
shmem org invite dana@example.com  # admins; add --role admin
shmem org accept acme              # the invitee
```

An invitation is addressed to an email or an account id. The invitee's
agent tells them about it in their next session, and it stays listed in
`shmem org` until they accept or decline. Accepting moves the account
out of the organization it was in.

Because groups do not span organizations, an account changes
organization only once it shares no group with the people it is leaving:
it leaves the groups it belongs to, and removes everyone else from the
groups it owns. The refusal names the groups.

An organization can also be tied to one at your identity provider (see
below). Then signing in to that organization there is what makes an
account a member here, with no invitation.

## Roles and removal

```bash
shmem org role dana@example.com admin
shmem org remove dana@example.com
shmem org leave
```

Any admin can change any member's role. An organization always keeps at
least one admin: demoting, removing or leaving as the last one is
refused.

Removing a member takes effect at once. They lose the organization's
projects and every group tie to its people, and fall back to the default
organization. What they shared stays in the organization's projects.

## Organization projects

A project an account owns disappears with the account. A project the
organization owns does not.

```bash
shmem org project create eng-memory --description "What engineering learned"
shmem org project share eng-memory acme/eng -p rw
shmem org project transfer team     # move one of your shared projects in
```

- **Access.** Admins can read and write every organization project.
  Everyone else reaches one through a group grant, `r` or `rw`. A project
  a member cannot reach is invisible to them: it answers as if it did
  not exist.
- **Creating.** Admins can always create one. Members can unless an
  admin turns that off (`shmem org set member-create-projects off`). A
  member who names no group gets a group of their own, named after the
  project, with write access.
- **Grants.** The project's creator and the organization's admins manage
  its grants. Only groups of the same organization can be granted.
- **Sharing into it.** Name it as a share target, as you would another
  account's project: `shmem share <id> --to acme/eng-memory`, or
  `target: acme/eng-memory` in a [share rule](../sharing-rules/).
- **Taking facts back.** A member can take back what they shared. Only
  an admin can remove what someone else shared, including what a
  departed member left.

**Organization groups.** An admin can create a group the organization
owns, `shmem admin group create eng --org`, which its admins manage.
Grant organization projects to these rather than to a member's own
group, so access does not depend on that member staying. Each
organization also has a built-in `<slug>/admins` group, holding its
admins.

**Transferring a project.** `shmem org project transfer <project>`
copies the facts shared into one of your projects, with who shared each
and when, into `<org>/<project>`, carries the group grants over, and
removes them from your own project. Shares aimed at the old name,
`you/<project>` or your own `<project>`, land in the organization's
project from then on. Your own memory is not changed.

## Operating organizations

The server's operator manages organizations with `shmem-mcp orgs`, run
as the server's user with the same `SHMEM_ROOT`. It is safe while the
server runs.

```bash
shmem-mcp orgs                                # list organizations
shmem-mcp orgs role default alice admin       # name the default organization's first admin
shmem-mcp orgs name default "Example Team"    # set a display name
shmem-mcp orgs map acme org_01ABC             # tie acme to an organization at the identity provider
```

- **The default organization's slug and name** come from
  `SHMEM_ORG_SLUG` and `SHMEM_ORG_NAME` the first time the server
  writes its records, and from the records after that.
- **Tying an organization to the identity provider.** With
  `orgs map <org> <id>`, an account whose sign-in token carries that id
  as its `org_id` claim is placed in the organization, and a member
  whose token no longer carries it is removed from it. The identity
  provider is then the authority for that organization's membership.
  Static keys carry no claim and are unaffected.
- **Records.** Organizations, members, roles and invitations are in
  `<root>/orgs.json`; each organization's projects are under
  `<root>/orgs/<slug>/`. Back both up with the rest of the root.

## Agent tools

Agents manage organizations through the server's MCP tools; a local
`shmem-mcp` relays them to the server you are signed in to. See
[MCP server](../mcp-server/#organization-tools-multi-user-http-only).
