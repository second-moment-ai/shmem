# Contributing

**Outside contributions:** please open issues. We don't accept pull requests
right now; [GOVERNANCE.md](GOVERNANCE.md) explains why and what's most useful
in an issue. Everyone taking part in issues and discussions here follows the
[Code of Conduct](CODE_OF_CONDUCT.md).

This file describes how the maintainers work, published so you can see how a
change gets from idea to release. Most changes are written with coding agents;
[AGENTS.md](AGENTS.md) holds the agent guidance (`CLAUDE.md` is a symlink to
it) and applies to humans just as well.

## Branches and pull requests

Every change lands through a pull request against `main`; nothing is committed
to `main` directly.

1. Branch from a freshly fetched `origin/main`. Local `main` may be stale.
   Maintainers use one git worktree per branch, so parallel sessions don't
   collide.
2. Commit as you go.
3. Rebase onto `origin/main` right before opening the PR, and again if it sits
   a while. Parallel work merges continuously, and a branch cut even minutes
   ago can conflict with a just-merged PR, sometimes semantically (two PRs
   adding the same config block). Rebasing surfaces that locally, where it can
   be resolved on purpose.
4. Push and open the PR.
5. A maintainer merges it once CI is green and the review is addressed.

## Before you push

```bash
make fmt    # CI rejects unformatted Go (gofmt -l)
make vet
make test
```

Editors running gopls format on save. Edits made without one, including by
scripts and agents, need `make fmt` before committing.

## CI and review

Every PR runs the test suite, an end-to-end smoke test, `govulncheck`,
CodeQL, a license check, and checks on the release and plugin
configuration. All must pass before merge. CodeQL's check passes with
medium-severity alerts open, so look at any new alerts it reports on the PR
too: fix them, or say why one is a false positive before it's dismissed.

An automated Claude review (`claude[bot]`) also runs as a check and posts
**once per PR**; later pushes aren't re-reviewed. Its findings get a response
before merge: fix what's right and push, and reply with reasoning to anything
you disagree with. Comments an agent posts on someone's behalf start with an
italic note naming the agent (*Comment authored by Claude Code.*), since
GitHub attributes them to the authenticated user.

## Commits and PR descriptions

Commit subjects are `area: what changed`, lowercase and imperative
(`status: count MCP servers configured in ~/.claude.json`). The body says why.
Agent-written commits carry a `Co-Authored-By` trailer.

A PR description is read cold, by someone without the conversation that
produced it. Write:

1. One summary sentence.
2. A few tight bullets on the details: cause, fix, anything surprising.
3. A few bullets on how it was tested, stating what was run and observed, not
   what was intended.

No headers, no restating the diff line by line, and no narrating approaches
tried and abandoned; the same goes for code comments. Links to the agent
session that produced a change are welcome.

## Everything here is public

Code, comments, test fixtures, commit messages, PR and issue text, and review
replies are all public. They carry no private context: no chat links,
internal documents, customer names, or details of non-GitHub infrastructure.
They also carry no personal details and nothing from anyone's shmem memory;
fixtures use invented data. See "Public repo hygiene" in
[AGENTS.md](AGENTS.md) for the specifics.

## Releases

A maintainer cuts a release by pushing an annotated `vX.Y.Z` tag on `main`.
`release.yml` checks that CI passed on `main` for the tagged commit (waiting
for it if it is still running), builds each OS's binaries in parallel, and
publishes the binaries, the Homebrew tap, the npm package, and the docs
bundle. The publishing job runs in the `release` environment, which holds
the publishing credentials and waits for a maintainer to approve the run, so
a tag alone ships nothing. Tag a commit that was the head of a push to `main` (with squash
merges, any merge commit): CI runs only for those.
