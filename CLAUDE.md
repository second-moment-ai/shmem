# CLAUDE.md

Guidance for Claude Code working in **shmem** — the public core repo.

## What this repo is (and what lives next door)

This repo is shmem itself: the CLI, the MCP server, storage, retrieval, QA,
sharing, and the local dashboard. It is the Go module
`github.com/second-moment-ai/shmem`, and it is where releases are cut.

**The infrastructure and commercial side is in
[second-moment-ai/shmem-service](https://github.com/second-moment-ai/shmem-service)**
— hosted deploy (`deploy/`), the Evidence.dev team dashboard (`dashboard/`),
`CHANGELOG.md`, and the private business material under `private/`. It has no
Go code and no test suite.

The project was one repo until 2026-09-28. The original was **renamed** to
`shmem-service` so this repo could take the name `shmem`, and core was removed
from its working tree on 2026-09-29. That history means two things worth
internalizing:

- **A bare `#NNN` in memory, notes, or conversation almost always means
  `shmem-service`.** This repo's PRs start at **#1** and are still in single
  digits; the service repo carries the full pre-split history up past **#557**.
  Anything above this repo's current max is the service repo. Low numbers are
  genuinely ambiguous — resolve them with an explicit
  `gh pr view <n> --repo second-moment-ai/<repo>` rather than guessing, and
  write the `--repo` flag in anything durable.
- **`git log` before 2026-09-28 lives in the service repo**, not here. This
  repo begins at a clean initial commit. Archaeology on pre-split code means
  going next door, even for files that now live here.

### Crossing the boundary

If a task turns out to belong to `shmem-service`, **say so and ask before
acting** — name the boundary, give the `cd ~/repos/second-moment-ai/shmem-service`
to switch, and let the user decide whether to switch or proceed. Do not
silently reach across and edit the sibling tree. PRs #547 and #495 are core Go
work that got stranded on the service repo exactly that way.

Signals that a task is *not* core: hosted deploy or EC2/SSM, the team
dashboard, `CHANGELOG.md`, DNS/TLS, auth keys or `keys.json`, pricing and
packaging, the R2 open-source launch program, or anything under `private/`.

### Local layout

Work happens in `~/repos/second-moment-ai/{shmem,shmem-service}`, with
worktrees under `~/repos/second-moment-ai/worktrees`. `~/repos/shmem` is
**historical reference only** — do not write there; its remote still points at
`shmem-service`.

Both checkouts intentionally share one shmem project namespace
(`.shmem/project` is `shmem` in each), because the share rules are keyed to
that name. The upside is continuity across the split; the cost is that
`shmem ask` blends core and hosted facts, so **check whether a recalled fact is
actually about this repo before acting on it.**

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

Changes are made on a branch and submitted as a pull request — never committed
directly to `main`.

1. Branch from a freshly fetched `origin/main`.
2. Commit as you go.
3. Rebase onto `origin/main` before opening the PR, and again if it sits a
   while. `main` moves, and rebasing surfaces conflicts locally rather than at
   merge time.
4. Push and open a PR against `main`.
5. CI must be green before merge. Run `make fmt` first — CI rejects
   unformatted Go.

See GOVERNANCE.md for how this project takes contributions.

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
  shmem-mcp/main.go      # MCP server binary
cli/                     # CLI subcommands (init, add, ask, query, delete, hook, docs at top level; status, project, group, build, migrate under admin)
mcpserver/server.go      # MCP tool functions (36 tools, testable without MCP)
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
| `SHMEM_QA_PROVIDER` | QA synthesis provider: `ollama`, `anthropic`, `bedrock`, `vertex`, `openai`, `gemini`, `openrouter`, or `mock` | `ollama` |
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
| `SHMEM_NO_MODEL_PROBE` | Disable the live provider model-list lookup (used to verify the configured model in `admin status` / `config show` and to suggest replacements when a model is retired) | unset (probing on) |
| `GEMINI_API_KEY` | Google Gemini API key | — |
| `SHMEM_GEMINI_API_KEY` | Alternative Gemini key | — |
| `OPENROUTER_API_KEY` | OpenRouter API key | — |
| `SHMEM_OPENROUTER_API_KEY` | Alternative OpenRouter key | — |

### Caller Identity & Auth

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_SHARING` | Sharing is opt-in: set to `on` to enable the sharing surfaces (CLI verbs, agent tools, ambient scans, notices); anything else leaves them all disabled. Once on, `SHMEM_SCAN=off` silences just the ambient scan while leaving the explicit verbs working. | off |
| `SHMEM_CALLER_USER` | Caller identity: user (e.g., "you@yourmachine"). Stamped on facts. Belongs in `~/.shmem/.env` (where `shmem init` writes it), **not** in a committed `.mcp.json` — a hardcoded value there overrides every collaborator's own identity. | — |
| `SHMEM_CALLER_AGENT` | Caller identity: agent (e.g., "claude-code"). Stamped on facts. | — |
| `SHMEM_API_KEY` | Bearer token for HTTP transports; unauthenticated if unset | — |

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
make snapshot                          # GoReleaser local build
```

**Never run `goreleaser release` by hand.** `release.yml` owns publishing, and a
manual run fights it over the release page and the tap formula.

Cross-platform: darwin/amd64, darwin/arm64, linux/amd64, linux/arm64, windows/amd64.

**Releases are cut here, by tagging this repo** — the tag publishes to the
public tap, and `shmem-service` only reacts (its `auto-deploy.yml` notices the
tap is ahead of what prod reports at `/health` and calls `deploy.yml`). No
credential crosses from this repo into the private one.

Two traps, both live as of 2026-09-28:

- **There is no release skill in this repo.** The only one
  (`.claude/skills/release/SKILL.md`) is in `shmem-service` and describes the
  **pre-split single-repo** pipeline, so it is wrong about where the tag goes.
  Do not follow it unrevised; it needs rewriting and relocating here.
- **`CHANGELOG.md` stayed in `shmem-service`.** A release therefore spans both
  repos: tag here, changelog there.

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

# Streamable HTTP with auth
SHMEM_API_KEY=my-secret shmem-mcp --transport streamable-http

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
- **Auth on HTTP transports**: Bearer token auth via `SHMEM_API_KEY` with constant-time comparison.

### Accepted risks

- **Prompt injection via stored facts**: Fact content is inserted verbatim into LLM prompts during QA synthesis. A writer who stores malicious facts could manipulate QA answers. Accepted because shmem is a personal memory tool — the user is the primary writer, and facts are trusted content.
- **SSRF via `SHMEM_OLLAMA_URL`**: The Ollama URL is used directly as an HTTP endpoint. A malicious value could point to internal services (e.g., cloud metadata endpoints). This is an admin-controlled environment variable, not user input — the person deploying shmem sets it.
- **Group-based access control**: Cross-user project access uses group membership with invite/accept workflow and per-project `.permissions.json`. Groups are stored in a central `groups.json` with flock-based concurrent access protection. Within a project, `caller_user`/`caller_agent` are metadata filters, not per-fact access boundaries.
- **Error message data leakage**: Some error paths may include prompt content or fact text. Low priority — errors go to stderr logs, not to end users in normal operation.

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
