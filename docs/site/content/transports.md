# Transports

`shmem-mcp --transport <mode>` selects one of three transports.

## stdio (default)

Spawned as a subprocess by the MCP client. No auth — process-level isolation. Used by Claude Code, Claude Desktop, Cursor when running locally.

```json
{
  "mcpServers": {
    "shmem": {
      "command": "shmem-mcp",
      "env": {
        "SHMEM_PROJECT": "my-project",
        "SHMEM_QA_PROVIDER": "anthropic",
        "SHMEM_CALLER_AGENT": "claude-code"
      }
    }
  }
}
```

API keys go in `~/.shmem/.env`, not in `.mcp.json` (which may be committed to
git). Caller identity belongs there too: `shmem init` writes
`SHMEM_CALLER_USER` to `~/.shmem/.env`, and values in a committed `.mcp.json`
`env` block take precedence over it — so hardcoding one would stamp a single
developer's identity on every collaborator's facts.

## sse / streamable-http

Long-lived HTTP. Used for shared team servers and remote/hosted deploys.

```bash
# HTTP with per-key bearer tokens
shmem-mcp --transport streamable-http --port 8705
#   reads keys.json from the root: ~/.shmem/keys.json, or $SHMEM_ROOT/keys.json
```

| Flag | Description | Default |
|------|-------------|---------|
| `--transport` | `stdio`, `sse`, or `streamable-http` | `stdio` |
| `--host` | Bind address (HTTP transports) | `127.0.0.1` |
| `--port` | Bind port (HTTP transports) | `8705` |

### API keys

Issue, list, rotate and revoke keys with `shmem-mcp keys`, run as the server's user with the same root (`SHMEM_ROOT` or `--root`; an explicit `--root` wins). Each command that changes `keys.json` prints its path. One key is enough for a single user:

```bash
shmem-mcp keys create alice@macbook --agent claude-code     # prints the token, once
shmem-mcp keys list                                         # ids, users, labels, dates; never tokens
shmem-mcp keys rotate k_3f9a1c0d2e4b --grace 24h            # new token; the old one works for 24h more
shmem-mcp keys revoke k_3f9a1c0d2e4b                        # stops working within a few seconds
```

`create` takes `--agent`, `--data-root` (the user's own data root on a multi-user server; omit it to serve the server root), `--label` (a note such as `ci`), and `--expires` (`90d`, `12h`, or a date such as `2027-03-01`). `rotate` copies the identity and label to the new key and takes `--grace` and `--expires`; without `--expires`, the new key gets the old one's lifetime, counted from now. Only the token goes to stdout, so `TOKEN=$(shmem-mcp keys create ci-bot)` captures it; notes go to stderr. Last-used times are not recorded.

A running server picks up changes to `keys.json` within a few seconds only if the file existed when it started. A server started without one is not checking keys: restart it after creating the first key.

The server stamps facts with the authenticated caller — callers cannot impersonate each other.

**keys.json** stores a SHA-256 hash of each token, never the token, so a copy of the file (a backup, a leaked Secret) can't be used to sign in. Tokens issued by `shmem-mcp keys` are 256 random bits, which is why a plain hash is enough; a hand-picked token migrated from a plaintext file (below) is only as strong as itself. Revoked keys stay in the file, marked with when they were revoked:

```json
{
  "hashed_keys": {
    "k_3f9a1c0d2e4b": {
      "sha256": "<hex SHA-256 of the token>",
      "user": "alice@macbook", "agent": "claude-code", "label": "laptop",
      "created": "2026-12-17T10:00:00Z", "expires": "2027-03-17T10:00:00Z"
    }
  }
}
```

**Plaintext keys.** Before hashed keys, `keys.json` mapped each token itself to an identity, under `"keys"`. Those entries still work, and the server logs a warning at every load while any remain. `shmem-mcp keys migrate` replaces each with its hash, in place: existing tokens keep working and the file is backed up first to `keys.json.plaintext-<time>.bak` (mode 0600; `--no-backup` skips it). That backup still holds the plaintext tokens, so delete it once the server is working. A hash of a short or hand-picked token (such as `sk-alice-abc123`) can be cracked offline, so `migrate` names every key that `keys create` didn't issue; replace those with `shmem-mcp keys rotate <id>`. Plaintext keys have no id, so migrate them before rotating or revoking them with `shmem-mcp keys`. An older shmem-mcp can't read hashed keys: given a migrated file it finds no keys and refuses every request, rather than running open.

`shmem-mcp keys` rewrites `keys.json` atomically and refuses to write if the file changed while it ran, so run one at a time and rerun if told to. To edit the file by hand instead, get the hash with `printf %s "$TOKEN" | shasum -a 256`; a malformed `sha256` makes the whole file fail to load.

The keys file is always `keys.json` in the root; `SHMEM_KEYS_FILE` is no longer read. A leftover `SHMEM_KEYS_FILE` naming any other file stops the server at startup, rather than leaving it to run without the keys it was pointed at.

Once a root has been served with authentication (`keys.json`, an identity provider, or `SHMEM_API_KEY`), the server leaves a `.auth-required` file in it, and a later start of that root with no authentication configured stops instead of running open. If `keys.json` goes missing, restore it. To serve the root without authentication on purpose, delete `.auth-required`.

Accounts need `streamable-http`. The `sse` transport can't pass the signed-in account to the server's tools, so a server with accounts (`keys.json` or an identity provider) refuses to start on `sse`. A single-user server, open or behind one shared `SHMEM_API_KEY`, can still use `sse`.

**Migrating off `SHMEM_API_KEY`.** The single shared `SHMEM_API_KEY` is deprecated and will be removed; the end state is `keys.json` alone. The server reads the variable only when no `keys.json` loads, so the two never need to coexist: once `keys.json` loads, the variable is ignored, and the server logs a warning at startup if it is still set. To move over, add the old token to `keys.json` as an entry with the identity it should map to, restart, then unset the variable.

- Uptime and health probes need no token: `GET /health` is served without auth and returns `{"status":"ok","version":...}`.
- Load balancers and orchestrators should use `GET /ready`, also served without auth. It answers `200 {"status":"ready"}` only while the server can take requests, and `503 {"status":"unavailable","reason":...}` while it is shutting down, when configured auth failed to start, or when the data directory can't be written (checked at most every 5 seconds). The log says why. `/health` answers whenever the process is up.
- On SIGTERM or Ctrl-C the server first keeps serving for `SHMEM_SHUTDOWN_DRAIN` (5 seconds by default) with `/ready` failing, so load balancers stop sending it traffic. Then it stops accepting connections, ends event streams, and gives other in-flight requests up to `SHMEM_SHUTDOWN_TIMEOUT` (20 seconds by default) to finish before closing what is left. The two add up: keep drain plus timeout (25 seconds by default) under the time your orchestrator waits before killing the process, often 30 seconds. A second signal stops the server at once.
- A service that does need to call MCP (a script, a CI job) gets its own `keys.json` entry rather than sharing a person's token. Give it the same `user` (and `root`, if the existing entry sets one) and it reads and writes the same memory. It can be revoked on its own with `shmem-mcp keys revoke`; `keys.json` hot-reloads, so no restart is needed. A reload that fails (invalid JSON, such as a trailing comma left behind by a hand edit, or no entries left) keeps the previous keys in force, revoked one included, so confirm the server logged `keys.json reloaded` rather than `keys.json auto-reload failed` before treating the token as gone.

If any auth is configured but none of it loads (for example, an unreadable `keys.json` and no other provider), the server refuses every request rather than run unauthenticated.

Behind a reverse proxy on the same host (TLS termination forwarding to `127.0.0.1:8705`), requests reach `shmem-mcp` on loopback carrying your public `Host` header. With auth configured that is accepted. A server running without auth refuses such requests (403, `invalid Host header`), as protection against DNS rebinding: put auth on it, or have the proxy send `Host: 127.0.0.1:8705` upstream.

**Per-user login (OIDC)**: set `SHMEM_OAUTH_ISSUER` and `shmem-mcp` also accepts OAuth access tokens from that OpenID Connect provider, so MCP clients that support OAuth (such as Claude Desktop connectors) can log each person in as themselves. The provider runs the login; `shmem-mcp` validates the token's signature, issuer, audience, and expiry, and takes the caller's verified email from the token or the provider's userinfo endpoint. SAML identity providers work through any OIDC broker in front of them.

```bash
SHMEM_OAUTH_ISSUER=https://auth.example.com \
SHMEM_SERVER_DOMAIN=shmem.example.com \
shmem-mcp --transport streamable-http --port 8705
```

- A caller's first login creates an account in `auth.db` under the server root: the account id is the email, and a new data root is made under `users/`. Roots never move and are never shared between accounts. If the email is already an account id in `keys.json`, the login is bound to that account and its root instead, so existing users keep their memory when they start signing in. A login that matches an account it can't adopt (ids differing only in case, or one already bound) is refused until the operator binds it. Only emails the provider marks verified (`email_verified`, in the token or from userinfo) are accepted. The binding is recorded in `auth.db`, so removing the key from `keys.json` afterwards doesn't end that person's sign-in access; offboard them at the provider, and delete the account (below).
- `SHMEM_SERVER_DOMAIN` is the server's public host. MCP clients are given `https://<host>/mcp`, and a token is accepted only if it was issued for that URL (its `aud`), so tokens the same provider issues for other applications are refused.
- `SHMEM_OAUTH_ALLOWED_DOMAINS` (e.g. `example.com,example.org`) limits sign-in to verified emails at those domains. Set it whenever the provider can vouch for people the server isn't meant for: one shared by several organizations, or one with open sign-up. Matching is exact, so list subdomains separately; wildcards aren't accepted, except `*` on its own, which allows any domain explicitly (the same as unset, for builds that require the variable). A value that names no domain stops the server at startup rather than lifting the limit, and the startup log shows the domains in force. It applies to OIDC sign-in only; `keys.json` accounts are unaffected.
- `SHMEM_AUTH_ANSWERS=1` has the server answer its accounts' questions: machines that sign in then send `shmem ask` and `ask_memory` here instead of looking for an LLM of their own, so nobody needs an API key. The server's LLM writes the answers, at the operator's cost. An account's answers draw on its own memory and on every project shared with it. Someone who chose an LLM on their machine (`shmem install --provider <name>`) keeps it. A machine records the setting when it signs in. One that signed in before it was on switches with `shmem install --provider account`; after you turn it off, one already signed in keeps asking here until it signs out and in again.
- `keys.json` keeps working alongside OIDC, and is tried first.
- **Moving `keys.json` users to sign-in.** `shmem-mcp accounts` lists every account and how it will sign in. An account whose id is its owner's email is adopted at that person's first sign-in, keeping its root. Any other account needs binding first: `shmem-mcp accounts bind <email> <account>` makes the first sign-in with that email use the existing account and its memory, instead of creating a new, empty one. Run it as the server's user, with the same `SHMEM_ROOT`; it is safe while the server runs.
- **Deleting an account.** `shmem-mcp accounts delete <account|email>` lists everything the server holds for an account: its `keys.json` keys, its sign-ins in `auth.db`, its data root and how much is in it, the groups it owns, belongs to or is invited to, and other accounts' grants to its groups. Nothing is deleted until you run it again with `--yes`. Then it revokes the keys (they stay in `keys.json`, marked revoked) and removes the sign-ins first, so access ends before any data goes, takes the account out of `groups.json` (deleting the groups it owns and the grants to them), and deletes everything in the data root, every project included. The emptied root directory is kept, holding only a `.shmem-account-deleted` marker, so its path is never given to a new account. Run it as the server's user, with the same `SHMEM_ROOT`; it is safe while the server runs, which stops honoring the revoked keys within seconds. A run that stops part-way says so; running the same command again finishes it, because the deletion is recorded in `account-deletions-pending.json` until it completes. It refuses a root that is a symbolic link, is the server root or holds it, or overlaps another account's root, comparing paths with symbolic links resolved. If `keys.json` is mounted on its own, as the Kubernetes chart mounts its Secret, it can't be rewritten in place: for an account with keys, the command refuses before changing anything, and the keys have to be revoked in the mounted file's source first. Deleting the account at the identity provider as well ends the person's sign-in: an access token issued before the deletion is otherwise good until it expires, and with the `auth.db` entry gone, a later sign-in with the same email starts a new, empty account. Not reached: backups, copies clients pulled to their own machines, and facts the account wrote into projects other accounts own.
- The CLI's OAuth client needs no registration: unless the server says otherwise, its client ID is the URL of a client metadata document this server publishes at `/oauth/shmem-cli.json`, which the provider fetches. `shmem login` signs in through the browser with a loopback redirect, and stays signed in by refreshing. `/auth/cli` tells the CLI which client ID to use and where to log out; `POST /auth/logout` asks the identity provider to end the caller's session, where it can.
- Unauthenticated requests get a 401 whose `WWW-Authenticate` header points at the Protected Resource Metadata (RFC 9728), served without auth at `/.well-known/oauth-protected-resource` and its path-suffixed form (`.../oauth-protected-resource/mcp`). A reverse proxy in front of `shmem-mcp` must pass those, `/oauth/shmem-cli.json`, `/auth/cli`, `/auth/logout` and `/auth/callback` through without adding auth of its own.
- `/auth/callback` is the page a browser lands on when `shmem login` runs where no browser can reach the machine (over SSH, or with `--no-browser`): it shows a sign-in code to paste back into the terminal. Its address carries a live authorization code, so keep this path's query string out of proxy and load-balancer access logs; `shmem-mcp` keeps no access log of its own. A provider with its own CLI client ID (rather than the metadata document) must list `https://<host>/auth/callback` as a redirect URI and set `SHMEM_AUTH_CALLBACK_REGISTERED=1` before the CLI uses the page.
- A request whose token the server can't verify, because its account database or the identity provider's userinfo endpoint is unreachable, times out, or answers 5xx or 429, gets a 503 with `Retry-After` and no `WWW-Authenticate` challenge, so clients don't send the user to sign in again. The cause is in the server log (`auth: could not verify a token: ...`), not the response. Signatures are checked against the provider's signing keys, which the server caches; a token signed with a key it can't fetch, or any OIDC token when the provider was unreachable at startup, is still answered 401.
- Identity providers that depart from these standards are adapted by an `oidcauth.Provider` (accepted tokens, the CLI's client ID, ending sessions, and optionally refusing tokens by their claims, such as the organization signed in to), set by a build of `shmem-mcp` that wraps `servermain.Main`. The standard build follows the standards.
- Fact links (`/f/{id}`) get a plain page from the server, or point at a web app elsewhere (`SHMEM_PERMALINK_BASE`; see [The HTTP API](#the-http-api)).

Client side (`.mcp.json`):

```json
{
  "mcpServers": {
    "shmem": {
      "type": "streamable-http",
      "url": "https://shmem.example.com/mcp",
      "headers": { "Authorization": "Bearer sk-alice-abc123" }
    }
  }
}
```

### Account service

Skip this unless you run several shmem servers and want `shmem login` to find the one each account lives on. With one server there is nothing to set.

Each server names the account service with `SHMEM_AUTH_ACCOUNT_SERVICE` (an `https` URL). It publishes the URL in `/auth/cli` as `account_service`, and `shmem login` then signs in this way:

1. It signs the person in through the browser as usual, but asks the identity provider for a token for the account service's URL (the `resource` parameter, RFC 8707), not for the server's.
2. It calls `GET <account service URL>/v1/me` with that token as a bearer token.
3. It reads the server from the answer and asks the identity provider for a token for that server, using the refresh token from step 1. The person signs in once.
4. It checks the token with that server and saves the server as this machine's remote.

The account service is yours to build. It must:

- **Accept only tokens issued for it.** Check the signature, issuer, expiry and that the audience is its own URL. A server refuses the account service's token and the account service must refuse a server's.
- **Answer `GET /v1/me`** with JSON:

  | Field | Meaning |
  |-------|---------|
  | `mcp_url` | The MCP URL of the server the account lives on (`https://eu.example.com/mcp`). Leave it out while there is none. |
  | `status` | A word for the account's state. `provisioning` with no `mcp_url` means "being set up": login asks again every two seconds for up to a minute. Any other status with no `mcp_url` stops sign-in. |
  | `message` | Optional. One line shown to the person when sign-in stops. |

- **Refuse with a 4xx** and `{"error": {"message": "..."}}` when the person may not have an account; login shows the message. A 5xx, a 429 or no answer means "unavailable": a machine that already syncs with the server it named stays there, and a machine that has never signed in is told to try again.

What the servers need in common:

- **One identity provider.** Login refuses a server whose provider differs from the one the person signed in with.
- **One client ID for the CLI, if you want a single sign-in.** By default each server is its own OAuth client (`/oauth/shmem-cli.json`), and a refresh token belongs to one client. Servers that share a client registered at the provider (an `oidcauth.Provider` with a CLI client ID) need one browser sign-in. Otherwise login signs in a second time, to the account's server.
- **A provider that honors `resource`** on the authorization request and on a refresh, and that knows the account service's URL and each server's URL as resources.

What login checks before it goes anywhere a server sent it:

- The account service's URL and the server it answers with must be `https` (plain `http` only between loopback hosts), with no credentials, query or fragment. Only a server on this machine may name an address on this machine or a private network.
- Leaving the named server's site needs the person's yes. A site is a registrable domain: `memory.example.com` and `accounts.example.com` are one site, `example.com` and `example.org` are two, and two tenants of a shared host (`a.github.io`, `b.github.io`) are two. An IP address or a single-label host matches only itself.
- The token for the account service is sent to it and nowhere else: a redirect is an error.
- A `/auth/cli` that can't be read (a 5xx, a timeout) stops sign-in, since it may name an account service. Only a 404 or a 401 there means the server has none.
- An account that has moved off the server this machine syncs with asks before syncing moves, whichever server was named.
- The local MCP server's `login` tool never answers these questions for the person. It stops and gives them the command to run in a terminal.

## The HTTP API

A server with accounts also serves an HTTP API under `/v1`, for programs
and web pages. It offers the same operations as the MCP tools, run by the
same code; an MCP tool is a presentation of one or more operations for a
model, and a `/v1` route is the same operation as JSON. The server's own
MCP-only tools are plumbing between a machine and its server (sync) or
settings of the machine itself.

| Route | Operation |
|---|---|
| `GET /v1/account` | The account the caller is signed in as (`whoami`) |
| `GET /v1/facts/{id}` | One fact, as the caller may see it (what `share_show` shows for a fact id), with its source, author and metadata |
| `GET /v1/facts/{id}/session?side=&limit=&project=` | The session around a fact: the facts `before` and `after` it, oldest first, `limit` a side (default 10, max 50). For a teammate's fact, only what they shared to the same project: `scope` is `shared`, and `project` names it. To read further, ask for the outermost fact with `side=before` or `side=after`, passing `project` back (`share_show` with `context`) |
| `GET /v1/nominations/{id}?to=<target>` | What sharing a nomination would publish (`share_show` with a nomination id) |
| `POST /v1/nominations/{id}/discard` | Discard a staged nomination (`discard_nomination`) |
| `GET /v1/shares/log?project=&since=&include_private=` | Share and unshare history (`share_log`) |
| `GET /v1/sharing` | The sharing setup: spaces, nominations awaiting review, recent auto-shares, share rules (`share_status`) |
| `PUT /v1/sharing` | Turn sharing on or off for the account: `{"enabled", "if_unset"}` (`set_sharing`) |
| `GET /v1/share-rules` | The share rules as text, with their version (`get_share_rules`) |
| `PUT /v1/share-rules` | Replace the share rules: `{"content", "version", "if_default"}`; a stale version is a 409 (`set_share_rules`) |
| `POST /v1/scans` | Start a share scan of new facts, or a replay of older memory with `since`; returns the job. A second replay while one runs is a 409 unless `replace` (`scan_shares`) |
| `GET /v1/scans/{id}` | A scan's job: `state` (`running`, `done`, `failed`, or `superseded` for a replaced replay), progress, result. A scan of new facts is kept for an hour, in the server's memory, so a restart loses it (its nominations stay) |
| `POST /v1/distillations` | Distill recent facts into one private fact: `{"about", "since", "project", "to"}` (`distill_facts`) |
| `POST /v1/shares` | Share facts or a nomination: `{"nomination_id" or "fact_ids", "to", "edited_content"}` (`share_facts`) |
| `DELETE /v1/shares/{id}?from=&only_this=&restage=` | Retract a shared fact, or a nomination's share (`unshare_facts`) |
| `POST /v1/share-updates` | What scans produced since the last call, each update once (`share_updates`) |
| `POST /v1/nominations/forget` | Forget nominations without a decision: `{"nomination_ids" or "all", "include_discarded", "dry_run"}` (`forget_nomination`) |
| `POST /v1/nominations/{id}/retarget` | Aim a nomination at another target: `{"to"}` (`retarget_nomination`) |
| `POST /v1/share-history/import` | Record sharing history from another workspace (`import_share_history`) |
| `POST /v1/projects/{project}/grants` | Grant a group access to a project: `{"group", "permission"}` (`share_project`) |
| `DELETE /v1/projects/{project}/grants?group=` | Revoke a group's access, or every group's (`unshare_project`) |
| `GET /v1/shared-projects` | Projects shared with the caller through their groups (`list_shared_projects`) |
| `GET /v1/groups` | Groups you own, belong to, and are invited to (`list_groups`) |
| `POST /v1/groups` | Create a group you own: `{"name"}` (`create_group`) |
| `DELETE /v1/groups/{owner}/{name}` | Delete a group you own, and every grant to it (`delete_group`) |
| `POST /v1/groups/{owner}/{name}/invitations` | Invite an account: `{"user"}` (`invite_to_group`) |
| `POST /v1/groups/{owner}/{name}/accept` | Accept an invitation (`accept_invitation`) |
| `GET /v1/groups/{owner}/{name}/members` | A group's roster, with display names (`members_of_group`) |
| `GET /v1/people` | Display names of you and the people in your groups (`people`) |
| `GET /v1/projects` | Your projects (`list_projects`) |
| `POST /v1/projects` | Register a project: `{"name", "description"}` (`create_project`) |
| `GET /v1/projects/{name}` | A project's fact count and grants (`project_info`) |
| `PATCH /v1/projects/{name}` | Rename a project: `{"to"}` (`rename_project`) |
| `DELETE /v1/projects/{name}` | Delete a project and every fact in it, irreversibly (`delete_project`) |
| `POST /v1/memories` | Store one fact (`add_memory`); body as its arguments |
| `POST /v1/recall` | Raw facts ranked by relevance (`recall_memory`); body as its arguments. Answers with the tool's text as `result` and the same facts whole as `facts`. An empty `query` is the latest facts, newest first |
| `POST /v1/ask` | A grounded answer with citations (`ask_memory`); body as its arguments. `answer_marked` is the answer with its citation markers left in. Both make LLM calls and can take tens of seconds |
| `POST /v1/memories/delete` | Delete facts, `{"fact_ids": [...]}` (`delete_memory`), or every fact a filter matches in your own store: `{"before", "project"}` for those older than a time, `{"all": true, "project"}` for a whole project. Answers with counts (`deleted`, `not_found`, `kept`, `retracted_from`) beside the tool's text |
| `GET /v1/stats?project=&authors=&days=` | Fact count, index sizes, storage (`get_stats`), with `facts` for the project. `authors=true` adds `authors` (facts by who stored them), and `days=N` adds `activity` (facts per day over the last N days) |
| `GET /v1/sources?project=` | Facts counted by origin (`list_sources`), as text and as `sources` |


**On your own machine.** `shmem dashboard` serves some of these routes
for the local store, to its own page: the memory routes, `GET
/v1/account`, `/v1/facts/{id}`, `/v1/facts/{id}/session`, `/v1/projects` and
`/v1/shared-projects`.
There the caller is the machine's user rather than an account, so
`/v1/account` names the account and server the machine syncs with (empty
when it has none), and `/v1/shared-projects` lists the shared projects
the store holds copies of. They are guarded as the dashboard is (its
token, loopback only), not by a bearer token.

**Credentials.** The account's bearer token, as for MCP
(`Authorization: Bearer …`), from every client. The API reads no cookies.
A web app signs its users in the way `shmem login` does (OAuth
authorization code with PKCE, as a public client) and sends the token it
gets.

**Web apps.** A page on another origin can read the API's answers only
if `SHMEM_API_ALLOWED_ORIGINS` names that origin. The server then answers
its CORS preflight before authentication (a preflight carries no token)
and marks every answer, errors included, readable by it; it never allows
credentials, since there are none to send. Fact links can point at such
an app: with `SHMEM_PERMALINK_BASE` set, `share_show` builds them on that
origin (`<base>/f/<id>`), and the server stops answering `/f/<id>` itself.
The app opens a link by calling `GET /v1/facts/{id}`, and
`GET /v1/facts/{id}/session` for what surrounds it.

**Errors** are JSON, `{"error": {"code": "…", "message": "…"}}`, with
the status the code implies: `invalid` 400, `unauthenticated` 401,
`forbidden` 403, `not_found` 404, `conflict` 409, `unavailable` 503 (with
`Retry-After`), `internal` 500. `not_found` also answers for what exists
but isn't shared with the caller, so an id never reveals that something
exists. Responses are `Cache-Control: private, no-store`.
