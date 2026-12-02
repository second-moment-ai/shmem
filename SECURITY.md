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

## What's in scope

The contents of this repository: the CLI, the MCP server, storage and retrieval,
the QA pipeline, sharing and permissions, sync, and the local dashboard.

The managed service at `shmem.secondmoment.ai` is operated separately from this
repository. Reports about it are welcome through the same channels.

## Known and accepted risks

These are documented design trade-offs rather than vulnerabilities, so a report
that rests on one of them will likely be closed as working-as-intended. If you
can show the impact is worse than described here, that is very much worth
reporting.

- **Prompt injection through stored facts.** Fact content is inserted verbatim
  into prompts during QA synthesis, so whoever can write facts can influence
  answers. shmem is a personal memory tool and the user is the primary writer.
  Note that this changes shape when sharing is on, and reports in that direction
  are in scope.
- **`SHMEM_OLLAMA_URL` as an SSRF vector.** The value is used directly as an
  HTTP endpoint. It is set by whoever deploys shmem, not by user input.
- **`caller_user` / `caller_agent` are metadata, not access boundaries.** Within
  a project they filter; they do not isolate. Cross-user access control is group
  membership and per-project permissions.
- **An organization is an access boundary, not an isolation boundary.** Sharing
  stays inside an organization because a group's members are all in one, checked
  when someone is invited and when they accept, and again on every cross-account
  read and write. Organizations on one server still share its process, its data
  root and its operator. An organization's admins read its projects, never a
  member's private memory. An organization tied to one at the identity provider
  trusts that provider's `org_id` claim for who its members are.
- **Error messages may contain prompt or fact text.** Errors go to stderr, not
  to end users in normal operation.
- **Telemetry reports are forgeable.** Anyone can POST a plausible heartbeat to
  `/v1/ping`, so the numbers downstream are only as trustworthy as any
  unauthenticated submission. The alternative is a credential, and a credential
  shipped to anonymous clients is not one.

## Mitigations

- **Concurrent writes.** `AddMemory` holds an exclusive `flock` on
  `<db_path>/.lock` around the load-insert-save cycle, so concurrent HTTP
  requests can't lose writes. SQLite handles its own concurrency in WAL mode;
  the lock covers the non-atomic page-file writes.
- **File permissions.** Data files are written `0600` and directories `0700`.
- **Path traversal.** Node IDs are validated before page files are written
  (`/`, `\`, and `..` are rejected).
- **Size limits.** Ollama responses are capped at 50MB, and `AddMemory`
  rejects facts over 1MB.
- **TOCTOU in project creation.** Projects are created with an atomic
  `os.Mkdir`, not `Stat` then `MkdirAll`.
- **Symlink following.** `DeleteProject` uses `os.Lstat` and refuses to delete
  a symlinked project.
- **Auth on HTTP transports.** Bearer tokens from `keys.json` (or the
  deprecated `SHMEM_API_KEY`) are compared in constant time; OIDC access tokens
  are checked for signature, issuer, audience, expiry, and a verified email.
  Configured auth that fails to load refuses every request rather than running
  open.
- **Unauthenticated `POST /v1/ping`.** The telemetry collector is served
  without auth, because the machines reporting to it are anonymous by design.
  Bodies are capped at 64KiB, non-`POST` and non-JSON requests are rejected,
  and outbound forwarding is bounded by a semaphore, so inbound volume can't
  become unbounded outbound connections. Forwarding is off unless both
  `SHMEM_TELEMETRY_FORWARD_URL` and `SHMEM_TELEMETRY_FORWARD_KEY` are set.
