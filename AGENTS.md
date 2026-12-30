# AGENTS.md

Guidance for coding agents working in **shmem**, whatever the harness.
`CLAUDE.md` is a symlink to this file, and `.claude/skills` to
`.agents/skills`, so every agent reads the same instructions and skills.
[docs/agents.md](docs/agents.md) covers per-harness setup and sandboxes.

## What this repo is

This repo is shmem itself: the CLI, the MCP server, storage, retrieval, QA,
sharing, sync, and the local dashboard. It is the Go module
`github.com/second-moment-ai/shmem`, and it is where releases are cut.
GOVERNANCE.md says what is and isn't here.

`.shmem/project` is checked in, so shmem tags memories captured while working
in this repo as project `shmem`.

### History before 2026-09-28

This repo starts at a clean initial commit on 2026-09-28. Earlier history,
issues, and PRs live in the private predecessor repo,
`second-moment-ai/shmem-service`, which carries numbering up past #557. So a
bare `#NNN` in older notes or memory, or any number above this repo's current
max, is probably that repo's. Resolve low numbers explicitly with
`gh pr view <n> --repo second-moment-ai/<repo>` rather than guessing, and
write the repo name in anything durable. See "Public repo hygiene" below for
when referencing it is appropriate.

## Project Overview

shmem is an external memory system for LLMs with multi-index retrieval. Single-binary Go distribution. The goal is to provide portable, human-readable long-term memory that works across different LLM providers.

### Core Concepts

- **Fact**: Raw data (user input or LLM response) with source, timestamp, and metadata. Facts are immutable - insert or delete only.
- **FactStore**: Append-only SQLite-backed storage for facts (WAL mode, SQLite C library via mattn/go-sqlite3).
- **MemoryDB**: Multi-index database coordinating FactStore and multiple indexes for intelligent retrieval.
- **KeywordIndex**: Keyword retrieval over a persisted SQLite FTS5 index (BM25 ranking, porter stemming), maintained at write time by triggers — no rebuild-from-scan on load.
- **TemporalIndex**: Time-sorted index for recency queries and context expansion (grep -C style).
- **EmbeddingIndex**: Dense-vector similarity via a pluggable embedder, on by default with in-process POTION `potion-retrieval-32M` (`SHMEM_EMBED_MODEL` overrides; `off` disables; off under `go test` unless a test sets it). Vectors are persisted in SQLite and embedded incrementally (no re-embed on reload), at most `db.RecallEmbedBudget` per recall; `shmem admin embed` backfills. A missing model is fetched out of band and never blocks a read or write.
- **QAPipeline**: Grounded QA over MemoryDB — retrieves facts (plus the asker's own facts for a question about the asker), ranks them again without a model (`internal/qa/ranking.go`: recency prior, light reranker, repeat folding, identifier links with same-session links (on) and parent links (off), each with an `off` setting; the reranker and links read the store's ranking index, `internal/store/ranking.go`), formats context, generates answers via LLM.

## Development Workflow

The maintainer workflow — branches, PRs, CI, review, PR descriptions — is in
[CONTRIBUTING.md](CONTRIBUTING.md); GOVERNANCE.md covers how the project takes
outside contributions. Changes land on a branch and through a pull request,
never directly on `main`. What follows is specific to agent sessions.

### Worktrees

Do all work in a worktree under `~/repos/shmem-worktrees`, one per branch,
never in the main checkout. Parallel sessions each get their own:

```bash
git fetch origin
git worktree add --no-track ~/repos/shmem-worktrees/<branch> -b <branch> origin/main
```

Local `main` may be stale, so always branch from freshly fetched `origin/main`.
`--no-track` keeps git from writing upstream tracking into `.git/config`,
which sandboxes protect; pushes name the URL explicitly instead (below).

### After pushing a PR

Tell the user the PR is up (with the link) right away, then follow CI in the
background rather than blocking the turn: `gh pr checks <n> --watch`. The
user shouldn't have to wait on CI to hear about the PR.

The automated Claude review (`claude[bot]`) runs as a CI check and posts
**once per PR**; later pushes are not re-reviewed. When CI completes, read the
review and its inline comments once
(`gh api repos/second-moment-ai/shmem/pulls/<n>/reviews` and
`.../pulls/<n>/comments`) and respond: fix legitimate findings and push, and
answer comments you disagree with, giving your reasoning.

A second review is the exception, not a step in the loop. Ask for one when
what you pushed after the first is new work the bot never saw: a different
approach, a new code path, a change to who can read or write what, or a fix
that grew well past the finding it answers. Don't ask for one to confirm
small, direct fixes to its own findings, or after a rebase, a rename or a
docs edit: your tests and the diff already cover those, and each review costs
the user a wait and another round of comments to answer. If you can't tell,
say what changed since the review and let the user decide.

To ask, post a top-level PR comment whose first line is `@claude review`, and
say below it what changed since the last pass. The review only starts when
the comment begins with the mention: a comment that opens with the
attribution note gets a 👀 reaction and no review. Put the note at the end of
that comment instead.

The same comments list holds CodeQL's: each alert the PR introduces is an
inline comment from `github-advanced-security[bot]`. Read those too, since
the CodeQL check passes with medium-severity alerts open. Fix real ones; for
a false positive, reply saying why so the user can dismiss it.

A PR is ready to merge when CI is green, the review is addressed and no new
CodeQL alert is unexplained. **The user merges PRs**, after reviewing them.

**Re-ground the user after background work.** A turn started by a background
notification (CI finishing, a review landing, any task you launched) wasn't
triggered by the user, and its reply becomes the last thing they read. Report
the async result, then restate what was still open from your last reply to
them: what is ready to try (with the commands, if you gave any), what you are
waiting on them for, and any question they haven't answered. Don't assume they
will scroll back past the interruption to find it.

### Images in a PR description

When a change is visible (a page, a dashboard, terminal output worth
showing), put a screenshot in the PR description. GitHub has no API for the
attachments its web editor makes, so use `scripts/pr-images.sh`, once the PR
is open:

```bash
scripts/pr-images.sh before.png after.png
```

It pushes the images to `refs/pr-assets/<PR number>` and prints a markdown
line for each, to paste into the description with `gh pr edit`. That ref is
not a branch: it doesn't show in the branch list, isn't fetched by a clone,
and needs no cleanup after the merge. Don't put images on a branch, and
don't send them to an outside image host.

The script works in any repository you can push to (`-r OWNER/REPO`, or run
it from that checkout). The images are as visible as the repository, so
here they are public: the hygiene rules below apply to what a screenshot
shows, too.

### Attribution

GitHub shows a **comment** (on an issue, PR, or review thread) as coming from
the authenticated user, so start every comment you post with an italic note
naming the agent that wrote it, e.g.:

> *Comment authored by Claude Code.*

Issue and PR **bodies** are exempt; they carry the agent's attribution line
at the end. So is a comment that asks `claude[bot]` for a review: it starts
with `@claude review` and carries the note last (see
[After pushing a PR](#after-pushing-a-pr)). Commits you write end with a `Co-Authored-By:` trailer naming the
agent and model.

### Public repo hygiene

Everything in this repo is public: code, comments, commit messages, PR and
issue text, review replies. Before writing any of it:

- **No private context.** No chat or Slack links, internal documents, customer
  or beta-user names, or details of non-GitHub infrastructure (cloud accounts,
  hosts, deploy mechanics, internal dashboards). The hosted endpoint
  `shmem.secondmoment.ai` is a public product URL and is fine.
- **No personal details or private memory.** Never put personal information
  (names beyond GitHub handles, emails, machine or user names, home-directory
  paths, account or fact IDs) or anything recalled from shmem memory that
  wasn't already public into PR descriptions, commit titles and messages, code
  comments, or test fixtures. Memory is private to its owner; restate what a
  change needs in your own words, and leave out who said what, when, and
  where. Fixtures use invented data (`alice@example.com`, `/home/user`), never
  real facts or identities copied from a store.
- **Agent session links are fine** in PR descriptions.
- **The private predecessor repo** (`second-moment-ai/shmem-service`) may be
  referenced only for cutover history: pre-split issues and PRs a change
  finishes or corrects. No other reference should be needed. If a change seems
  to need one, stop and raise it, because the line between public and private
  may be in the wrong place.

### Sandboxed sessions

The checked-in harness configs sandbox shell commands, with one network
allowlist and one set of writable paths across harnesses: GitHub, the Go
module proxy, `shmem.secondmoment.ai`, the built-in QA/LLM providers, the Go
caches, `~/.shmem`, and `~/repos/shmem-worktrees`. Builds, tests, `gh`, and
shmem itself work sandboxed. The traps that cost the most time:

- **Push over HTTPS, not SSH**; sandbox proxies can't tunnel SSH:
  `git -c credential.helper= -c credential.helper='!gh auth git-credential' push https://github.com/second-moment-ai/shmem.git <branch>`.
  The empty `credential.helper=` keeps a stale keychain token from winning;
  the `failed to store` message it prints is harmless.
- **Force-pushing a branch pushed only by URL** needs an explicit lease:
  `git fetch <url> <branch>`, then
  `git push --force-with-lease=refs/heads/<branch>:$(git rev-parse FETCH_HEAD) <url> <branch>`.
- **`gh run view --log-failed`** caches under `~/.cache/gh`; prefix it with
  `XDG_CACHE_HOME="$TMPDIR"`.
- **`go install`** writes to `~/go/bin`, which isn't writable; set
  `GOBIN="$TMPDIR"`.

What needs the sandbox off, and each harness's specifics, are in
[docs/agents.md](docs/agents.md#sandboxes).

## Build & Test

```bash
make build             # Generate docs + build bin/shmem and bin/shmem-mcp
make test              # Run all tests
make fmt               # gofmt the tree — run before every commit; CI gates on it
make vet               # go vet (CI runs this too)
make install           # Generate docs + install to $GOPATH/bin
go mod tidy            # Clean up dependencies
go test -tags sqlite_fts5 -bench=. -benchmem ./internal/store/ ./benchmarks/  # Run benchmarks
```

SQLite is the C library (`mattn/go-sqlite3`), so building needs cgo and a C
compiler, and every `go build`/`go test` needs `-tags sqlite_fts5` for the
FTS5 keyword index; the Makefile passes it, and a binary built without it
refuses to start. Raw `go` commands outside `make` need the tag too, or set
`GOFLAGS=-tags=sqlite_fts5`. Releases cross-compile the Linux and Windows
targets with zig (`scripts/install-zig.sh`) and build macOS natively, which
is why `release.yml` builds the darwin targets on a macOS runner. It splits
the build per OS with GoReleaser Pro (`--split`, then `continue --merge`);
`make snapshot` and CI's cross-build use plain GoReleaser.

Tests must not use the root of whoever runs them. A package whose tests
reach a store calls `testhome.Isolate` in `TestMain`, or its tests set
`SHMEM_ROOT` to a `t.TempDir()`. As a backstop, the SQLite driver refuses,
under test, to open a database under the root or database path the test
process started with, and CI fails if the suite leaves a `~/.shmem` behind.
`SHMEM_TEST_INHERIT_ROOT=1` lifts the refusal, to run a test against a real
store on purpose.

CI rejects unformatted Go code (`gofmt -l`) and vet failures. Editors with
gopls format on save; edits made without one (scripts, agents) must run
`make fmt` before committing.

## Architecture

```
cmd/
  shmem/main.go          # CLI binary
  shmem-mcp/main.go      # MCP server binary (calls servermain.Main)
cli/                     # CLI subcommands (init, add, ask, query, delete, hook, docs at top level; status, project, group, build, migrate under admin)
mcpserver/server.go      # MCP tool functions (testable without MCP)
mcpserver/operations.go  # Operations (internal/ops) behind the MCP tools and the HTTP API (/v1, httpapi.go)
servermain/              # The shmem-mcp program as a package, for builds that wrap it
serverauth/              # HTTP auth: Verifier/Directory interfaces; keysfile/ (keys.json), oidcauth/ (OIDC tokens), accountdb/ (auth.db)
internal/
  ops/                   # Operation, Caller, coded errors: one set of operations, every transport an adapter
  types/                 # Fact, Source, CallerIdentity
  store/                 # SQLite-backed FactStore + FTS5 keyword index + embedding vectors (WAL mode, SQLite C library)
  index/                 # TemporalIndex, EmbeddingIndex
  db/                    # MemoryDB: multi-index coordinator (FTS5-backed keyword)
  llm/                   # LLM interface + providers: Ollama, Anthropic, OpenAI, Gemini, OpenRouter, Mock
  qa/                    # QA pipeline: rank, format, prompt, extract
  rankterms/             # Words and identifiers the model-free ranking reads (no model)
  config/                # Env file loading (~/.shmem/.env)
  ignore/                # .shmemignore pattern filtering (redact, substitute, drop)
  projects/              # Project management (~/.shmem/projects/)
  permissions/           # Group management, project sharing, access control
  tokens/                # Token estimation and budget packing
benchmarks/              # Go benchmark tests + comparison scripts
docs/site/content/       # The published docs, also embedded in the binary (`shmem docs`)
```

## Key Design Decisions

- **SQLite for facts** via `mattn/go-sqlite3` (the C library, cgo; built with `-tags sqlite_fts5`). Registered as the `sqlite` driver by `internal/sqlitedrv`, which also runs `_pragma=` DSN parameters on each connection
- **Keyword index persisted in SQLite (FTS5)**, maintained at write time; the temporal index is in-memory and built lazily on first recall; the embedding index persists vectors in SQLite
- **Disk is ground truth**: MCP server reloads from disk on every operation
- **Full-scan for small datasets**: Below 10K facts, direct scoring achieves optimal accuracy
- **SHMEM_QA_PROVIDER**: Separate LLM provider for QA synthesis vs routing
- **Operations first, transports as adapters**: a server capability is an operation (`internal/ops`, registered in `mcpserver/operations.go`) with typed input and output, a kind (read/write), a `/v1` route and coded errors. MCP tools and the HTTP API both call it; business logic never lives in a tool handler or a route. `TestOperationParity` holds every tool to running operations or being MCP-only for a stated reason (sync, this machine), and every operation to being run by a tool, so MCP and `/v1` offer the same set.
- **Metadata keys shmem uses are registered**: a key shmem acts on or vouches for has an entry in `internal/types/metakeys.go` (stamped, reserved, or a reserved value), which is what keeps callers from setting or forging it; there is no key prefix. A key shmem writes only to describe a fact goes in the descriptive list in `metakeys_guard_test.go` instead. `TestMetaKeysRegistered` reads the module's source and fails on a key in neither, so a new key needs a decision about its class; it does the same for a new value shmem compares `kind` with, which is reserved in the registry or listed as free in the test.
- **Author stamp ≠ account identity**: `caller_user` (from `SHMEM_CALLER_USER`) is a device-qualified author stamp; `owner_user` and every authorization check use the account identity from the bearer token. Never reconcile the two by parsing (an account id can itself be an email).

## Where the details live

The published docs are the reference; read them rather than guessing:

- **Configuration** — every environment variable (LLM providers, keys,
  caller identity, auth), MCP client setup, server transports, and the
  author-stamp/account-identity rules: [reference.md](docs/site/content/reference.md).
  Sharing settings: [sharing.md](docs/site/content/sharing.md).
- **Internals and performance**: [how-it-works.md](docs/site/content/how-it-works.md).
- **Threat model** — what's mitigated and which risks are accepted:
  [SECURITY.md](SECURITY.md). Check it before changing auth,
  file handling, or anything that reaches the network.

## Releases

**Releases are cut by tagging this repo.** An annotated `vX.Y.Z` tag on `main`
runs `release.yml`, which requires CI on `main` to have passed for the tagged
commit and then publishes the binaries, the Homebrew tap, the npm package, and the docs bundle. Only
maintainers cut releases, and not without being asked to.

**Release notes are written, not generated.** The workflow publishes each
release with an install pointer only; a maintainer then sets its notes, which
describe what changed for people who run shmem. The generated commit log stays
off (`.goreleaser.yaml` says why).

**Announce a release once its notes are set.** The `Announce release`
workflow (`announce-release.yml`, run by hand with the tag) posts the notes'
summary and headlines to the community Discord. It refuses a release that
still has only the install pointer; `dry_run` shows the message first.

**Never run `goreleaser release` by hand.** `release.yml` owns publishing, and a
manual run fights it over the release page and the tap formula. `make snapshot`
builds locally without publishing anything; it needs a Mac, like the release.

## Memory (shmem)
<!-- shmem-memory-snippet: v3-cli -->

This project uses shmem for cross-session memory. Hooks save the conversation
automatically — never call `shmem add` unless the user explicitly says "remember this".

### Reading from memory — default-on, not opt-in

**Trigger phrases.** If the user's message contains any of these, your first
action must be `shmem ask` *before* generating a response:
- "where were we", "pick up", "last time", "we discussed", "remember when",
  "per your earlier comment", "as we said"
- A name (person, project, decision, file) you don't have in conversation context
- Historical-state questions ("have we shipped X", "status of Y", "did we decide Z")
- Architectural / design decisions where prior context would matter

**Default to asking when unsure.** The signal to reach for memory is "this
prompt references something not in my visible context," not "the user used a
magic word." If you can't fully ground the answer from what you can see, ask.

```bash
shmem ask "<the question>"        # synthesized answer (preferred for most reads)
shmem query "<keywords>"          # raw timestamped facts; useful with --since 1h, --source user
```

The CLI reads a date or time without a time zone as local time; give a UTC
time with a trailing `Z` (`--since 2026-12-01T00:00:00Z`).
