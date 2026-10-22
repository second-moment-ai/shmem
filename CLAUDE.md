# CLAUDE.md

Guidance for Claude Code working in **shmem**.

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
- **FactStore**: Append-only SQLite-backed storage for facts (WAL mode, pure Go driver).
- **MemoryDB**: Multi-index database coordinating FactStore and multiple indexes for intelligent retrieval.
- **KeywordIndex**: Keyword retrieval over a persisted SQLite FTS5 index (BM25 ranking, porter stemming), maintained at write time by triggers — no rebuild-from-scan on load.
- **TemporalIndex**: Time-sorted index for recency queries and context expansion (grep -C style).
- **EmbeddingIndex** *(opt-in)*: Dense-vector similarity via a pluggable embedder (`SHMEM_EMBED_MODEL`). Vectors are persisted in SQLite and embedded incrementally (no re-embed on reload). Off by default.
- **QAPipeline**: Grounded QA over MemoryDB — classifies questions, retrieves facts, formats context, generates answers via LLM.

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

### After pushing a PR

Tell the user the PR is up (with the link) right away, then follow CI as a
**background** task rather than blocking the turn:
`gh pr checks <n> --watch`. The user shouldn't have to wait on CI to hear
about the PR.

The `claude[bot]` review runs as a CI check and posts **once per PR**; later
pushes are not re-reviewed. When CI completes, read the review and its inline
comments once (`gh api repos/second-moment-ai/shmem/pulls/<n>/reviews` and
`.../pulls/<n>/comments`) and respond: fix legitimate findings and push, and
answer comments you disagree with, giving your reasoning. A PR is ready to
merge when CI is green and the review is addressed. **The user merges PRs**,
after reviewing them.

**Re-ground the user after background work.** A turn started by a background
notification (CI finishing, a review landing, any task you launched) wasn't
triggered by the user, and its reply becomes the last thing they read. Report
the async result, then restate what was still open from your last reply to
them: what is ready to try (with the commands, if you gave any), what you are
waiting on them for, and any question they haven't answered. Don't assume they
will scroll back past the interruption to find it.

### GitHub comments are attributed to the authenticated user

When posting a **comment** to GitHub (on an issue, PR, or review thread),
start it with an italic note that Claude wrote it:

> *Comment authored by Claude Code.*

GitHub shows the comment as coming from the authenticated user, so without the
note readers can't tell. Issue and PR **bodies** are exempt; they already
carry Claude Code attribution.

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
- **Claude Code session links are fine** in PR descriptions.
- **The private predecessor repo** (`second-moment-ai/shmem-service`) may be
  referenced only for cutover history: pre-split issues and PRs a change
  finishes or corrects. No other reference should be needed. If a change seems
  to need one, stop and raise it, because the line between public and private
  may be in the wrong place.

### Sandboxed sessions

The checked-in settings enable the Bash sandbox. Most commands work sandboxed:
`gh` (`enableWeakerNetworkIsolation` grants the trust-store access Go binaries
need for TLS), git over HTTPS, and `go build`/`go vet`/`go test`, including in
worktrees, since the settings make the default Go build cache
(`~/Library/Caches/go-build` on macOS, `~/.cache/go-build` on Linux) and
`~/repos/shmem-worktrees` writable and allow localhost binding for
`httptest`-based tests. Dependency changes (`go get`, `go mod tidy`,
`go install`) also work sandboxed: the module cache (`~/go/pkg/mod`) is
writable and `proxy.golang.org`/`sum.golang.org` are allowed. `go install`
still writes binaries to `~/go/bin`, which isn't writable, so point `GOBIN` at
`$TMPDIR`. With a custom `GOCACHE` or `GOMODCACHE`, add it to `allowWrite` in
`.claude/settings.local.json`. shmem itself also runs sandboxed: local reads and
writes (`~/.shmem` is writable), and remote sync to `shmem.secondmoment.ai`
and the built-in QA/LLM providers, which are in `allowedDomains`. Not covered:
a custom `SHMEM_OPENAI_BASE_URL`; add that host to `allowedDomains` yourself.

Needs the sandbox off (expect a permission prompt):

- **File operations outside the repo, the worktrees directory, and the session
  scratchpad**, including `shmem upgrade`, which replaces binaries in
  `~/.local/bin`.
- **`git fetch`/`git push` over SSH**, since the sandbox proxy can't tunnel
  SSH. Use HTTPS instead, which works sandboxed:
  `git -c credential.helper= -c credential.helper='!gh auth git-credential' push https://github.com/second-moment-ai/shmem.git <branch>`.
  The empty `credential.helper=` clears helpers from system config first; on
  macOS the `osxkeychain` helper can otherwise serve a stale token that lacks
  gh's `workflow` scope. The `failed to store` message it prints is harmless.
- **Worktree operations on paths outside `~/repos/shmem-worktrees`.** Removing
  a worktree that was created unsandboxed can also fail on its
  `.git/worktrees/<name>` metadata; rerun the remove or `git worktree prune`
  unsandboxed.

Forms that keep git and gh sandboxed:

- **`git worktree add --no-track`.** Without it, git writes upstream tracking
  into `.git/config`, which the sandbox protects, and the add half-completes.
  Tracking isn't needed, because pushes name the URL explicitly. Relatedly,
  `git branch -D` prints a harmless `could not lock config file` warning.
- **Force-pushing a rebased branch.** Bare `--force-with-lease` fails when the
  branch was only pushed by URL, since there's no remote-tracking ref to check
  the lease against. Fetch the branch and pass the lease explicitly:
  `git fetch <url> <branch>`, then
  `git push --force-with-lease=refs/heads/<branch>:$(git rev-parse FETCH_HEAD) <url> <branch>`.
- **`gh run view --log-failed`** and other gh log fetches cache under
  `~/.cache/gh`, which the sandbox blocks. Prefix with `XDG_CACHE_HOME="$TMPDIR"`.
- **Opening web links:** `open https://…` runs outside the sandbox via
  `sandbox.excludedCommands`. The exclusion only matches a bare `open https://…`
  and is scoped to `https://` on purpose: bare `open` also launches apps, opens
  files, and dispatches custom URL schemes, so don't widen it.

If you keep worktrees somewhere other than `~/repos/shmem-worktrees`, every
build and test in them will prompt for permission. Follow the convention, or
add your location to `allowWrite` in `.claude/settings.local.json`.

## Build & Test

```bash
make build             # Generate docs + build bin/shmem and bin/shmem-mcp
make test              # Run all tests
make fmt               # gofmt the tree — run before every commit; CI gates on it
make vet               # go vet (CI runs this too)
make install           # Generate docs + install to $GOPATH/bin
go mod tidy            # Clean up dependencies
go test -bench=. -benchmem ./internal/store/ ./benchmarks/  # Run benchmarks
```

CI rejects unformatted Go code (`gofmt -l`) and vet failures. Editors with
gopls format on save; edits made without one (scripts, agents) must run
`make fmt` before committing.

## Module

`github.com/second-moment-ai/shmem`

## Architecture

```
cmd/
  shmem/main.go          # CLI binary
  shmem-mcp/main.go      # MCP server binary (calls servermain.Main)
cli/                     # CLI subcommands (init, add, ask, query, delete, hook, docs at top level; status, project, group, build, migrate under admin)
mcpserver/server.go      # MCP tool functions (36 tools, testable without MCP)
servermain/              # The shmem-mcp program as a package, for builds that wrap it
serverauth/              # HTTP auth: Verifier/Directory interfaces; keysfile/ (keys.json), oidcauth/ (OIDC tokens), accountdb/ (auth.db)
internal/
  types/                 # Fact, Source, CallerIdentity
  store/                 # SQLite-backed FactStore + FTS5 keyword index + embedding vectors (WAL mode, pure Go)
  index/                 # TemporalIndex, EmbeddingIndex
  db/                    # MemoryDB: multi-index coordinator (FTS5-backed keyword)
  llm/                   # LLM interface + providers: Ollama, Anthropic, OpenAI, Gemini, OpenRouter, Mock
  qa/                    # QA pipeline: classify, format, prompt, extract
  config/                # Env file loading (~/.shmem/.env)
  ignore/                # .shmemignore pattern filtering (redact, substitute, drop)
  projects/              # Project management (~/.shmem/projects/)
  permissions/           # Group management, project sharing, access control
  tokens/                # Token estimation and budget packing
benchmarks/              # Go benchmark tests + comparison scripts
```

## Key Design Decisions

- **SQLite for facts** via `modernc.org/sqlite` (pure Go, no CGO)
- **Keyword index persisted in SQLite (FTS5)**, maintained at write time; the temporal index is in-memory and built lazily on first recall; the opt-in embedding index persists vectors in SQLite
- **Disk is ground truth**: MCP server reloads from disk on every operation
- **Full-scan for small datasets**: Below 10K facts, direct scoring achieves optimal accuracy
- **SHMEM_QA_PROVIDER**: Separate LLM provider for QA synthesis vs routing

## Configuration

### LLM Provider

API keys go in `~/.shmem/.env` (loaded by both `shmem` and `shmem-mcp` on startup). Non-secret config goes in `.mcp.json`.

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_QA_PROVIDER` | QA synthesis provider: `ollama`, `anthropic`, `bedrock`, `vertex`, `openai`, `gemini`, `openrouter`, `claude-cli`, `codex-cli`, or `mock`. `claude-cli` / `codex-cli` answer through a signed-in Claude Code (`claude -p`, Haiku by default) or Codex (`codex exec`) headlessly — no API key, but each answer spends the user's agent plan; `shmem install` picks one only as a last resort and says so. With nothing configured or detectable, `ask` (CLI and MCP) uses the default remote's QA if one is set, else fails with setup instructions. | auto-detect (`shmem install` writes it) |
| `SHMEM_QA_MODEL` | Model for QA synthesis (ask_memory). For `bedrock`, use a **cross-region inference-profile ID** (e.g. `us.anthropic.claude-haiku-4-5-20251001-v1:0`, or `eu.`/`apac.` in those partitions) — current Anthropic models on Bedrock reject the bare foundation-model ID on invoke. Unset → defaults to the Haiku 4.5 profile for the region. For `vertex`, the model name selects the family: `gemini-*` (default `gemini-2.5-flash`) or `claude-*` (e.g. `claude-haiku-4-5@20251001` — Claude is served only from some locations, so set `SHMEM_VERTEX_LOCATION` accordingly). | provider-specific |
| `SHMEM_LLM_PROVIDER` | Routing provider (for large trees) | `ollama` |
| `SHMEM_LLM_MODEL` | Model name for routing | `qwen2.5:1.5b` (ollama) / `claude-haiku-4-5-20251001` (anthropic) / `gpt-5.6-luna` (openai) |
| `SHMEM_OLLAMA_URL` | Ollama server URL | `http://localhost:11434` |
| `SHMEM_EMBED_PROVIDER` | Provider for the opt-in embedding index: `ollama` or `openai`. Needed when the QA/LLM provider has no embeddings API (e.g. `anthropic`). | falls back to `SHMEM_QA_PROVIDER` → `SHMEM_LLM_PROVIDER` → `ollama` |
| `ANTHROPIC_API_KEY` | Anthropic API key (in `~/.shmem/.env`) | — |
| `SHMEM_ANTHROPIC_KEY` | Alternative Anthropic key (avoids env var collisions) | — |
| `SHMEM_AWS_REGION` | AWS region for the `bedrock` provider (falls back to the AWS chain: `AWS_REGION` / profile) | — |
| `SHMEM_AWS_AUTH_REFRESH` | Command run once before each Bedrock client build to refresh AWS credentials (e.g. an SSO wrapper). Keep it fast/non-interactive — it runs per invocation. | — |
| `SHMEM_VERTEX_PROJECT` | GCP project ID for the `vertex` provider (falls back to `GOOGLE_CLOUD_PROJECT`). Required when `SHMEM_QA_PROVIDER`/`SHMEM_LLM_PROVIDER` is `vertex`. Credentials come from Application Default Credentials: `GOOGLE_APPLICATION_CREDENTIALS` (a service-account key), `gcloud auth application-default login`, or GCE/GKE workload identity. | — |
| `SHMEM_VERTEX_LOCATION` | Vertex region for the `vertex` provider (falls back to `GOOGLE_CLOUD_LOCATION`), e.g. `us-central1` for Gemini or `us-east5` for Claude. `global` is also accepted for models that support it. | `us-central1` |
| `OPENAI_API_KEY` | OpenAI API key | — |
| `SHMEM_OPENAI_API_KEY` | Alternative OpenAI key | — |
| `SHMEM_OPENAI_BASE_URL` | Base URL for OpenAI-compatible APIs (Together AI, Groq, etc.) | `https://api.openai.com/v1` |
| `CLAUDE_CONFIG_DIR` / `CODEX_HOME` / `GEMINI_CLI_HOME` | The agents' own config-dir overrides; `shmem install` honors them for writing hooks and finding history to import (default `~/.claude`, `~/.codex`, `~/.gemini`). OpenCode's config follows `XDG_CONFIG_HOME`. | — |
| `SHMEM_NO_MODEL_PROBE` | Disable the live provider model-list lookup (used to verify the configured model in `admin status` / `config show` and to suggest replacements when a model is retired) | unset (probing on) |
| `GEMINI_API_KEY` | Google Gemini API key | — |
| `SHMEM_GEMINI_API_KEY` | Alternative Gemini key | — |
| `OPENROUTER_API_KEY` | OpenRouter API key | — |
| `SHMEM_OPENROUTER_API_KEY` | Alternative OpenRouter key | — |

### Caller Identity & Auth

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_SHARING` | Sharing is opt-in: set to `on` to enable the sharing surfaces (CLI verbs, agent tools, ambient scans, notices); anything else leaves them all disabled. Once on, `SHMEM_SCAN=off` silences just the ambient scan while leaving the explicit verbs working. | off |
| `SHMEM_CALLER_USER` | Caller identity: user (e.g., "you@yourmachine"). Stamped on facts. Belongs in `~/.shmem/.env` (where `shmem install` and `shmem init` write it), **not** in a committed `.mcp.json` — a hardcoded value there overrides every collaborator's own identity. | — |
| `SHMEM_CALLER_AGENT` | Caller identity: agent (e.g., "claude-code"). Stamped on facts. Set per tool (an MCP `env` block, a hook's `--caller-agent`), not in `~/.shmem/.env`, where the old `claude-code` default is ignored. Unset, the CLI uses the agent running it (Claude Code, Codex) or `cli`, and `shmem-mcp` uses the client's handshake name. | detected |
| `SHMEM_OAUTH_ISSUER` | Per-user OIDC login on HTTP transports (`serverauth/oidcauth`); accounts provisioned on first login into `<root>/auth.db` | — |
| `SHMEM_SERVER_DOMAIN` | The server's public host; MCP is at `https://<host>/mcp`, which OIDC tokens must be issued for. Required with an issuer | — |
| `SHMEM_API_KEY` | Deprecated: one shared bearer token for HTTP transports; use `<root>/keys.json`. Unauthenticated if no auth is configured | — |

**Author stamp vs. account identity.** `SHMEM_CALLER_USER` is the *author
stamp* (`caller_user`), routinely device-qualified (`you@yourmachine`). The
hosted server has its own *account identity*, derived from the bearer token
(the `user` field in `keys.json`), and that is what `owner_user` holds and what
every authorization decision — including every share — is checked against.
The two are NOT reconcilable by parsing: an account id may itself contain `@`
(an email), so "strip after @" would resolve `alice@example.com` to `alice`.

- `shmem whoami` shows both and exits non-zero when they disagree.
- Shares canonicalize the author to the account on push and preserve the
  original stamp under an `author_stamp` metadata key — no re-attribution.
  Only facts this machine authored are canonicalized; a replica of someone
  else's fact is pushed with its author untouched.
- Locally, once the account identity has been learned (any `shmem whoami`,
  `push`, or `pull` caches it in the URL-keyed sync state), hosted-mode
  writes stamp `owner_user` from the account directly — no drift. Before
  that, and in local-only mode, `owner_user` defaults to `caller_user`
  ("writer is owner"). `shmem admin migrate-owner-identity` backfills
  pre-existing facts and never touches authorship; without `--from` it
  migrates ONLY the current author stamp — other owners may be teammates'
  pre-`via` replicas and need an explicit `--from`.

### MCP Configuration (Claude Desktop)

API key goes in `~/.shmem/.env` (not in `.mcp.json`):

```bash
# ~/.shmem/.env
ANTHROPIC_API_KEY=sk-ant-api03-...
```

```json
{
  "mcpServers": {
    "work-memory": {
      "command": "shmem-mcp",
      "env": {
        "SHMEM_PROJECT": "work-frontend",
        "SHMEM_CALLER_AGENT": "claude-desktop",
        "SHMEM_QA_PROVIDER": "anthropic",
        "SHMEM_QA_MODEL": "claude-haiku-4-5-20251001"
      }
    }
  }
}
```

## Distribution

```bash
make snapshot                          # GoReleaser local build (nothing is published)
```

**Never run `goreleaser release` by hand.** `release.yml` owns publishing, and a
manual run fights it over the release page and the tap formula.

Cross-platform: darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, windows/amd64.

**Releases are cut by tagging this repo.** An annotated `vX.Y.Z` tag on `main`
runs `release.yml`, which re-runs CI on the tagged commit and then publishes
the binaries, the Homebrew tap, the npm package, and the docs bundle. Only
maintainers cut releases, and not without being asked to.

## Performance

Go implementation outperforms the original Python on LOCOMO benchmark (5882 facts):
- Recall p50: Go 0.9ms vs Python 1.0ms
- Insert 1000 facts (batch): Go ~17ms vs Python 37ms
- Full-scan mode up to 10K facts; capped index-based retrieval above that

### MCP Server Transports

| CLI Flag | Description | Default |
|----------|-------------|---------|
| `--transport` | `stdio`, `sse`, or `streamable-http` | `stdio` |
| `--host` | Bind address for HTTP transports | `127.0.0.1` |
| `--port` | Bind port for HTTP transports | `8705` |

Examples:
```bash
# STDIO (default, no auth needed — process-level isolation)
shmem-mcp

# Streamable HTTP with per-key auth from ~/.shmem/keys.json
shmem-mcp --transport streamable-http

# SSE on custom port, no auth (dev mode, logs warning)
shmem-mcp --transport sse --port 9000
```

## Security

### Mitigated

- **Concurrent write race**: `AddMemory` acquires an exclusive `flock` on `<db_path>/.lock` around the load-insert-save cycle, preventing concurrent HTTP requests from losing writes. SQLite handles its own concurrency via WAL mode; the flock protects the non-atomic tree page file writes.
- **File permissions**: All data files written with `0600`, directories with `0700` (user-private).
- **Path traversal**: Node IDs validated before writing page files (rejects `/`, `\`, `..`).
- **Response size limit**: Ollama HTTP responses capped at 50MB via `io.LimitReader`.
- **Fact size limit**: `AddMemory` rejects facts larger than 1MB.
- **TOCTOU in project creation**: Uses atomic `os.Mkdir` instead of `Stat` + `MkdirAll`.
- **Symlink following**: `DeleteProject` uses `os.Lstat` and refuses to delete symlinked projects.
- **Auth on HTTP transports**: Bearer token auth via `keys.json` (or the deprecated `SHMEM_API_KEY`) with constant-time comparison, and optional OIDC access tokens (signature, issuer, audience, expiry, verified email). Configured auth that fails to load refuses all requests rather than running open.
- **Unauthenticated `POST /v1/ping` fan-out**: the telemetry collector (`internal/ping`) is served without auth on every HTTP transport, because the machines reporting to it are anonymous by design. Bodies are capped at 64KiB, non-`POST` and non-JSON are rejected, and outbound forwarding is bounded by a semaphore so inbound request volume cannot translate into unbounded outbound connections against the configured collector. Forwarding is off unless `SHMEM_TELEMETRY_FORWARD_URL` **and** `SHMEM_TELEMETRY_FORWARD_KEY` are both set.

### Accepted risks

- **Prompt injection via stored facts**: Fact content is inserted verbatim into LLM prompts during QA synthesis. A writer who stores malicious facts could manipulate QA answers. Accepted because shmem is a personal memory tool — the user is the primary writer, and facts are trusted content.
- **SSRF via `SHMEM_OLLAMA_URL`**: The Ollama URL is used directly as an HTTP endpoint. A malicious value could point to internal services (e.g., cloud metadata endpoints). This is an admin-controlled environment variable, not user input — the person deploying shmem sets it.
- **Group-based access control**: Cross-user project access uses group membership with invite/accept workflow and per-project `.permissions.json`. Groups are stored in a central `groups.json` with flock-based concurrent access protection. Within a project, `caller_user`/`caller_agent` are metadata filters, not per-fact access boundaries.
- **Error message data leakage**: Some error paths may include prompt content or fact text. Low priority — errors go to stderr logs, not to end users in normal operation.
- **Telemetry reports are forgeable**: anyone can POST a plausible heartbeat to `/v1/ping`, so the numbers downstream are only as trustworthy as any unauthenticated submission — treat a sudden spike as unexplained, not as growth. Accepted because the alternative is a credential, and a credential shipped to anonymous clients is not one. Not a regression: the Segment write key this replaced was injected at release time and sat extractable inside every published binary.

## Known Limitations

1. **Multi-hop queries hardest**: Queries spanning multiple topics score lowest since relevant facts don't share keywords with each other.

## Future Work

- Scrub sensitive data from error messages
- Vector ANN index (e.g. `sqlite-vec`) if the embedding index's brute-force cosine becomes a bottleneck at scale

## Memory (shmem)
<!-- shmem-memory-snippet: v2-cli -->

This project uses shmem for cross-session memory. Hooks save the conversation
automatically — never call `shmem add` unless the user explicitly says "remember this".

### Reading from memory — default-on, not opt-in

**At session start**, before responding to the user's first message, run:
```bash
shmem ask "What was the last thing we worked on in this directory?"
```

Do this every session. The cost of a miss (silently generating an answer that
contradicts memory) is much worse than the cost of a redundant query.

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
