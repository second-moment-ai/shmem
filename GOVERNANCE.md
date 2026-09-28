# Governance

## Who maintains shmem

shmem is built and maintained by Second Moment AI, Inc. Roadmap, design direction,
and what lands in the repository are decided by the company.

This is a single-vendor open-source project, not a community-governed one. We'd
rather say that plainly than have you work it out from an unanswered pull
request.

## What's here and what isn't

This repository is shmem itself: the CLI, the MCP server, storage and retrieval,
the QA pipeline, sharing and permissions, sync, and the local dashboard. It is
designed for single-player use and supports multi-player if you want to run your
own server. All of it is Apache 2.0 and free to use, including commercially.

What isn't here is the managed service — provisioning, billing, the team console,
enterprise SSO, and the infrastructure behind `shmem.secondmoment.ai`. That's how
the project is funded. If you self-host, you need nothing from us.

## We want issues, not pull requests

**Please open issues.** Bug reports, wrong or empty answers, missing capability,
docs that misled you, questions about how something works — all of it is useful,
and it's the main reason this repository is public.

**We do not accept pull requests.** A PR sent to this repository will be closed
with thanks and without review. That isn't a judgment on the code, and it isn't
permanent policy — it's an honest reflection of two things:

- We can't commit the review capacity that contributed code deserves, and a PR
  that sits open for months is worse than one that's declined in a day.
- Every merged change is something we maintain indefinitely. Right now we'd
  rather spend that budget on the product being correct than on a wider surface.

If you've found a bug and know the fix, say so in the issue. A clear description
of the cause and the change is genuinely faster for us to act on than a patch we
have to review, and you'll usually see it shipped sooner.

If you need shmem to behave differently for your own use, the license permits
that without asking us. Fork it.

## Security

Do not report security issues in a public issue. See [SECURITY.md](SECURITY.md).

## Licensing of contributions

We require a signed Contributor License Agreement before accepting any
contribution.

Apache 2.0 §5 already grants us a license to anything submitted for inclusion:

> Unless You explicitly state otherwise, any Contribution intentionally submitted
> for inclusion in the Work by You to the Licensor shall be under the terms and
> conditions of this License, without any additional terms or conditions.

That is enough to *use* a contribution, but not to relicense one. §5 conveys a
license, not ownership, so contributed code would stay pinned to Apache 2.0 even
if the rest of the project moved. We would rather keep that option open than
discover it is closed.

Nothing is pending on this in practice — we don't accept pull requests, so there
is nothing yet for the agreement to cover. Saying it here is the point: if we
open the door later, it should be a decision rather than a project, and no one's
work should sit in limbo while we sort out paperwork.

## This can change

If we open the project to contributions, this file changes first and says so.
Until then, what's written here is what we actually do.
