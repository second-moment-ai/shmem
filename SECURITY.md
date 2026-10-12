# Security

## Reporting a vulnerability

**Please don't open a public issue for a security problem.**

Email **[hello@secondmoment.ai](mailto:hello@secondmoment.ai)** with `security`
in the subject line. If you'd rather use GitHub, [private vulnerability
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
- **Error messages may contain prompt or fact text.** Errors go to stderr, not
  to end users in normal operation.

A fuller list of what is mitigated and what is accepted lives in
[CLAUDE.md](CLAUDE.md) under "Security".
