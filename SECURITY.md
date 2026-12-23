# Security

## Reporting a vulnerability

**Please don't open a public issue for a security problem.**

Email **[security@secondmoment.ai](mailto:security@secondmoment.ai)**. If you'd
rather use GitHub, [private vulnerability
reporting](https://github.com/second-moment-ai/shmem/security/advisories/new)
opens an advisory visible only to you and the maintainers.

Useful things to include, to whatever extent you have them: what an attacker can
do, the version (`shmem --version`) and platform, and the smallest reproduction
you can manage. A clear description of the cause is more useful than a working
exploit, and we'd rather you didn't send one.

We'll acknowledge your report within three business days and tell you whether
we're treating it as a vulnerability. If we are, we'll keep you updated as we
work on it and credit you in the advisory unless you'd rather we didn't.

Please give us a chance to ship a fix before describing the issue publicly.
We're a small team and we'd rather earn that by being responsive than ask for it
in a policy.

## Supported versions

Fixes ship in the next release; there are no backports. Run the latest
release (`shmem upgrade`).

## What's in scope

The contents of this repository: the CLI, the MCP server, storage and retrieval,
the QA pipeline, sharing and permissions, sync, the local dashboard, the log
gateway, and the release and install path.

The managed service at `shmem.secondmoment.ai` is operated separately from this
repository. Reports about it are welcome through the same channels.

## Threat model

What shmem protects is the memory store: every prompt, answer and tool call
your coding agents produced, which makes it worth stealing and worth
poisoning. This is who we defend it against.

- **Other accounts on a shared server.** A signed-in user must not read, write,
  delete or enumerate another account's memory, or reach anything beyond the
  projects shared with them.
- **Web pages in your browser.** Any page can aim requests at `127.0.0.1`. The
  local dashboard and log gateway must not let one read your memory, change
  it, or write into it.
- **Other users on the same machine.** They must not reach your store or your
  local listeners, or plant files that change what shmem does for you.
- **The content your agents read.** A cloned repo, a README, a web page or a
  teammate's shared fact is untrusted. It must not be able to change where
  your memory goes or which rules apply to it, or escape the files it came
  in.
- **The release path.** What `install.sh` and `shmem upgrade` install must be
  what this repository's release workflow built.

We assume a self-hosted server runs on a host you control, behind a firewall or
a TLS-terminating proxy, with its data directory readable only by the service
account. See [Running a server](#running-a-server).

## Known and accepted risks

These are documented trade-offs rather than vulnerabilities, so a report that
rests on one of them will likely be closed as working-as-intended. If you can
show the impact is worse than described here, that is very much worth
reporting.

- **Prompt injection through stored facts.** Fact content is inserted into
  prompts during QA, so whoever can write facts can influence answers. In
  single-player use the writer is you and your agents. With sharing on,
  teammates' shared facts reach your answers too. shmem keeps a fact's text
  from imitating the prompt's own headers and citation references, but not
  from carrying instructions. Reports of a shared fact passing as your own,
  or escaping its place in the prompt, are in scope.
- **Agents can widen sharing.** The MCP tools let an agent accept an
  invitation, set share rules and share a project without a separate
  confirmation, so an agent steered by injected text can do the same. Run
  agents with tool approval if that matters to you, and review what was shared
  with `shmem share log`.
- **Auto-share relies on model judgment.** A `mode: share` rule publishes what
  the scan model nominates and the share check passes, without your review.
  Both calls read the text being shared. Use `mode: draft` for anything
  sensitive.
- **Grants cover history.** Someone who joins a group can read everything
  already shared into its projects.
- **The server's LLM reads your facts.** With sharing on, the server's scan
  model reads your new facts. When `ask_memory` runs on the server (a hosted
  remote and no local LLM), its QA model reads the facts it retrieves.
- **Capture keeps what your agents saw.** Built-in redaction covers common key
  formats, not every secret. Add your own patterns with
  [`.shmemignore`](docs/site/content/shmemignore.md).
- **Dashboard sign-in on loopback.** Browsers share cookies across every port
  on `127.0.0.1`, so while you're signed in, another local web server you visit
  can receive that run's session cookie. It is good only until the dashboard
  stops, and never holds the long-lived token.
- **The embedding model is downloaded unpinned.** With embeddings on (the
  default), the POTION model files are fetched over HTTPS from
  `huggingface.co` on first use, without a checksum, and cached under the
  user cache directory (`GO_POTION_HOME`). They are loaded as data (a tensor
  file and a tokenizer description), not run as code, so the expected harm
  of a tampered model is skewed retrieval ranking.
  `SHMEM_EMBED_DOWNLOAD=off` stops the download; `SHMEM_EMBED_MODEL=off`
  turns embeddings off.
- **`SHMEM_OLLAMA_URL` as an SSRF vector.** The value is used directly as an
  HTTP endpoint. It is set by whoever deploys shmem, not by user input.
- **`caller_user` / `caller_agent` are metadata, not access boundaries.** Within
  a project they filter; they do not isolate. Cross-user access control is group
  membership and per-project permissions.
- **Error messages may contain prompt or fact text.** Errors go to stderr, not
  to end users in normal operation.
- **Telemetry reports are forgeable.** Anyone can POST a plausible heartbeat to
  `/v1/ping`, so the numbers downstream are only as trustworthy as any
  unauthenticated submission. The alternative is a credential, and a credential
  shipped to anonymous clients is not one.

## Mitigations

**Accounts and isolation (HTTP server)**

- **Auth.** Bearer tokens from `keys.json` (or the deprecated single shared
  `SHMEM_API_KEY`, which gives every caller the same identity and so no
  per-account isolation) are compared in constant time. `keys.json` stores
  a SHA-256 hash of each token rather than the token, and honors per-key
  expiry and revocation. Tokens issued by `shmem-mcp keys` are 256 random
  bits, so the plain hash can't be reversed; plaintext entries from older
  versions still work, with a warning, until `shmem-mcp keys migrate`, which
  flags any hand-picked token for rotation, since its hash is only as hard
  to crack as the token is to guess. OIDC access tokens are checked for
  signature, issuer, audience, expiry, and a verified email. Configured
  auth that fails to load refuses every request rather than running open.
- **Where a server sends a client.** A server may name an account service, and
  that service names the server an account lives on, which is where
  `shmem login` then syncs this machine's memory. Login follows only `https`
  URLs (plain `http` between loopback hosts), sends the account service's
  token nowhere else and follows no redirect with it, refuses a server whose
  identity provider differs from the one the person signed in with, and lets
  only a server on this machine name a loopback or private address. Leaving
  the named server's site (its registrable domain) needs the person's yes at
  a terminal; the `login` MCP tool never gives it. Inside one site there is
  no question, so whoever controls a name under a server's domain, or its
  account service, can move its users' syncing to another server under that
  domain that the same identity provider issues tokens for.
- **Auth can't silently disappear.** A data root served with authentication
  gets an `.auth-required` marker. A later start of that root with no
  authentication configured stops instead of running open.
- **Accounts need `streamable-http`.** The `sse` transport can't carry the
  signed-in account to the tools, so a server with accounts refuses it.
- **Project names stay inside the caller's data.** Every name that becomes a
  path is checked to be a single project name, and an `owner/project`
  reference must name exactly one project the caller was granted.
- **Sharing routes by the facts' own project.** A project's rules apply only to
  that project's facts; facts in no project follow global rules only, and a
  moment spanning projects is always a draft for review. A scan stages at most
  three moments per window.

**Local surfaces**

- **Dashboard.** It answers only to loopback hostnames, which defeats DNS
  rebinding, and only to a signed-in browser or a request carrying the token
  in `~/.shmem/dashboard-token`. Cross-origin writes are refused, and a content
  security policy allows only the dashboard's own script.
- **Log gateway.** `shmem gateway serve` refuses requests from a browser and
  accepts only OTLP protobuf. Set `--token` when other users share the machine.
- **Local MCP server.** The default transport is stdio, which no other
  process can reach. HTTP transports bind to `127.0.0.1` by default and,
  without auth, keep the MCP SDK's DNS-rebinding check, which stops web pages
  but not other users on the machine: on a shared machine, use stdio or give
  an HTTP server `keys.json`.
- **Files a repo controls.** A `.shmem/project` marker counts only as a small
  regular file naming one project; one planted by another user in a shared
  directory such as `/tmp` is refused. `shmem init` won't write through a
  repo's symlinks, and `import --from files` follows a link only to a target
  inside the folder being imported.

**Storage**

- **File permissions.** The fact store, `remotes.json`, `.env`, `auth.db`
  and the dashboard token are written `0600`, and shmem's directories `0700`.
- **Concurrent writes.** Writes take an exclusive `flock` on the store, and
  SQLite runs in WAL mode, so concurrent requests can't lose writes.
- **Size limits.** Facts over 1MB are rejected, and Ollama responses are capped
  at 50MB.
- **Project creation and deletion.** Projects are created with an atomic
  `os.Mkdir`, and `DeleteProject` refuses to delete a symlinked project.

**Releases**

- **Checksums.** `install.sh` and `shmem upgrade` verify each download against
  the release's `checksums.txt` before installing it.
- **Provenance.** From v0.3.48, release archives and the docs bundle carry a
  build-provenance attestation. To check one:
  `gh attestation verify <archive> --repo second-moment-ai/shmem --signer-workflow second-moment-ai/shmem/.github/workflows/release.yml --source-ref refs/tags/vX.Y.Z`.
  The tag ties the check to one release; without it, an archive from any
  attested release passes.
  The install script and `shmem upgrade` don't check it; it is there for
  verifying a download by hand.
- **Publishing.** Releases publish from a protected environment that only
  version tags can deploy to.

**Telemetry**

- **Unauthenticated `POST /v1/ping`.** The telemetry collector is served
  without auth, because the machines reporting to it are anonymous by design.
  Bodies are capped at 64KiB, non-`POST` and non-JSON requests are rejected,
  and outbound forwarding is bounded by a semaphore, so inbound volume can't
  become unbounded outbound connections. Forwarding is off unless both
  `SHMEM_TELEMETRY_FORWARD_URL` and `SHMEM_TELEMETRY_FORWARD_KEY` are set.
- **Unauthenticated `GET /v1/latest`.** Every HTTP `shmem-mcp` answers the
  clients' update check with the latest release version, without auth, since
  the clients asking are anonymous. It accepts only `GET`/`HEAD` and records
  nothing. The GitHub lookup behind it is cached, so however many requests
  arrive, the server asks GitHub at most about once per hour.
  `SHMEM_NO_UPDATE_CHECK` or telemetry off disables the lookup, and the
  endpoint then answers 503.
- **Operator notices.** `/v1/latest` can also carry short notices, from the
  file `SHMEM_NOTICES_FILE` names, and clients show them to users and their
  agents. Their text reaches agents, so clients treat it as untrusted: at
  most five notices, text cut to 280 characters and stripped of control,
  format and bidi characters, links kept only when `https` on the host that
  served them, and every line labelled `shmem notice:`. Notices come only
  from the first-party check (HTTPS to shmem's own host, or whatever
  `SHMEM_UPDATE_CHECK_URL` names), never from GitHub.

## Running a server

A checklist for a self-hosted team server. [Team setup](docs/site/content/team-setup.md)
covers the steps themselves.

- **Use `--transport streamable-http`.** It is the only transport that keeps
  accounts apart.
- **Terminate TLS in front of it.** Bind shmem to `127.0.0.1` behind a reverse
  proxy that serves HTTPS, or keep it on a private network behind a firewall.
  Bearer tokens and memory cross this connection.
- **Never run a reachable server without auth.** With no `keys.json`, no
  identity provider and no `SHMEM_API_KEY`, every request is served unscoped.
  shmem only warns about this.
- **Prefer an identity provider.** With `SHMEM_OAUTH_ISSUER`, people sign in
  with short-lived tokens, and `SHMEM_OAUTH_ALLOWED_DOMAINS` limits who can
  create an account. With `keys.json`, give each person their own key
  (`shmem-mcp keys create`) and their own `root`, set `--expires` on keys
  that should not live forever, and revoke a key when its owner leaves.
- **Lock down the data directory.** Run shmem as its own user, keep its root
  `0700`, and treat backups of it like the store itself: they hold every
  account's memory, `keys.json` and `auth.db`.
- **Choose the LLM provider deliberately.** The server's QA and scan models
  read the facts they work on.
- **Stay current.** Fixes ship in releases; upgrade the server when one ships.
