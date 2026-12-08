# shmem

Long-term memory for LLMs. Ask questions about past conversations and get grounded answers.

```
You: "When did I last go to the dentist?"

shmem: "You visited the dentist on March 15th for a routine cleaning.
        They recommended scheduling a follow-up in 6 months."
```

shmem stores every conversation turn as a fact, indexes it for fast retrieval, and answers natural language questions with a grounded QA pipeline — no hallucination, because every answer is backed by stored facts.

## Results

**96.2% QA accuracy** on [LongMemEval](https://arxiv.org/abs/2410.10813) — 500
questions, 50 max facts, judged by Claude Sonnet 5 (run 2026-09-14, Claude Fable 5.1).

Twenty-four models were measured on the same retrieved facts, so the comparison
isolates reasoning over context rather than retrieval quality. Retrieval itself is
keyword + temporal (no LLM calls during search). Full leaderboard, per-question-type
breakdown, and accuracy-vs-cost frontiers: **[benchmarks](https://shmem.secondmoment.ai/docs/latest/benchmarks/)**.

Those numbers are regenerated from the run data on every refresh — the benchmarks
page is the source, not this README.

## Key properties

- **LLM-native**: Uses LLM calls for semantic operations (summarization, QA). No vector database or embedding service required — retrieval fuses keyword (FTS5/BM25), temporal recency, and a local in-process embedding index (POTION, no API key) that is on by default.
- **Single binary**: Go, zero runtime dependencies, cross-platform.
- **CLI-first, MCP-capable**: `shmem ask` and `shmem query` are first-class for clients with shell access (Claude Code, Codex, Antigravity). An MCP server with 41 tools covers clients without shell access (Claude Desktop, Cursor) and remote/hosted deployments.
- **Fast**: SQLite-backed storage. Sub-millisecond recall on 6K facts. Batch insert 1K facts in 17ms.
- **Scalable**: Direct scoring below 10K facts for optimal accuracy; capped index-based retrieval above that.

## Install

```bash
# macOS / Linux / WSL
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

That installs `shmem` and `shmem-mcp`, then runs `shmem install`, which sets everything up without asking questions: it wires every agent it detects (Claude Code, Codex, Antigravity, OpenCode) with capture hooks, imports their past sessions, and picks an LLM to answer with — an API key in your environment, a local Ollama model, or your signed-in Claude Code or Codex. Then:

```bash
shmem ask "what was I working on last week?"
```

Everything stays local; there is no account. `shmem login` is the next step when you want this memory on other machines or shared with teammates.

Already installed? `shmem upgrade`, then `shmem install` once to connect agents you already have. After that, agents you install are connected on their own.

Or download the [latest release tarball](https://github.com/second-moment-ai/homebrew-tap/releases/latest)
for your platform, then run `shmem install`:

```bash
tar xzf shmem_*.tar.gz
cp shmem_*/shmem shmem_*/shmem-mcp /usr/local/bin/   # or anywhere on your PATH
shmem install
```

Or build from source:

```bash
git clone https://github.com/second-moment-ai/shmem && cd shmem
make install    # installs to $GOPATH/bin
shmem install
```

## Getting started

`shmem install` gives each agent it finds capture hooks that auto-save every turn, shmem's memory tools (`ask_memory`, `recall_memory`, …) as an MCP server registered in the agent's user config, and a short note on when to reach for them. Nothing is written into your repos.

To give a repo its own project tag, run `shmem init` inside it. It writes `.shmem/project`, which you can commit so teammates' sessions in the repo land in the same project, and changes nothing else:

```bash
shmem init              # project named after the directory
shmem init my-app       # or name it
```

**First-run note**: shmem stores everything in a single unified database at `~/.shmem/db/`. Project is a *tag* on each fact, not a separate database — so `shmem ask "..."` searches across everything by default. Use `--here` to scope to your current directory's project, `--project NAME` to scope to any tag, or `--mine` to filter to facts you authored. See [docs/site/content/projects.md](docs/site/content/projects.md) for the full model.

For detailed setup options (local Ollama, Anthropic API, team server), see [**Get Started**](docs/site/content/get-started.md).

## CLI

The primary interface for Claude Code and other shell-capable clients:

```bash
shmem ask "When did I last have coffee?"               # Ask a question (QA pipeline)
shmem ask -v "What have I been working on?"            # Verbose: shows timing + fact count
shmem query coffee -n 5                                # Search memories (multi-index retrieval)
shmem query -s user --full                             # Filter by source, show full content
shmem query --since 7d "deployment"                    # Time-filtered search
shmem add "I had coffee with Sarah today"              # Add a memory (user source)
shmem add --source llm "User prefers dark mode"        # Add with explicit source tag
shmem query --ids "old mistake" | shmem delete --stdin # Delete matching facts
shmem admin status                                     # Project, fact count, setup check
shmem admin project list                               # List memory projects
shmem admin project share my-app -g alice/team -p rw   # Share a project with a group
shmem admin group create team                          # Create a group
shmem admin group invite alice/team bob                # Invite a user
shmem import --from files --project notes ~/notes/     # Import a directory of files
shmem import --from snapshot history.ndjson -p hist    # Load a memory snapshot (NDJSON)
```

See [docs/site/content/reference.md](docs/site/content/reference.md) for the full command reference.

## MCP server

For clients without shell access (Claude Desktop, Cursor) or for remote/team deployments, `shmem-mcp` exposes 41 tools over stdio or HTTP. The core set:

| Tool | Description |
|------|-------------|
| `add_memory` | Store a fact with source (user, llm, tool) and optional caller identity |
| `recall_memory` | Search for facts by keyword relevance, with optional caller/source filters |
| `ask_memory` | Grounded QA — retrieves facts, formats context, generates a synthesized answer |
| `delete_memory` | Delete facts by ID |
| `get_stats` | Fact count, index sizes, operation counts |
| `list_sources` | Count facts by source type |
| `list_projects` | List all memory projects |
| `current_project` | Get the active project name and path |
| `whoami` | The account identity your token authenticates as (what shares are authorized against) |
| `create_group` | Create a group for project sharing |
| `delete_group` | Delete a group you own |
| `invite_to_group` | Invite a user to your group |
| `accept_invitation` | Accept a pending group invitation |
| `list_groups` | List your groups and pending invitations |
| `share_project` | Share a project with a group (read or read-write) |
| `unshare_project` | Remove group access from a project |
| `list_shared_projects` | List projects shared with you |

To register `shmem-mcp` with an MCP client `shmem install` doesn't wire (Claude Desktop, Cursor), add an entry like this:

```json
{
  "mcpServers": {
    "shmem": {
      "command": "shmem-mcp",
      "env": {
        "SHMEM_CALLER_AGENT": "claude-desktop"
      }
    }
  }
}
```

API keys go in `~/.shmem/.env`, not in `.mcp.json`. Caller identity
(`SHMEM_CALLER_USER`) also lives in `~/.shmem/.env` — `shmem install` writes it
there, so the server entry carries no one developer's identity. For a shared server (`--transport streamable-http`), put bearer tokens in `keys.json` in the server's root, or set `SHMEM_OAUTH_ISSUER` for per-user login. See [docs/site/content/mcp-server.md](docs/site/content/mcp-server.md) for transport details.

## How it works

```
┌────────────────────────────────────────────────┐
│             MCP / CLI Interface                │
│    (add_memory, recall_memory, ask_memory)     │
└───────────────────┬────────────────────────────┘
                    │
┌───────────────────▼────────────────────────────┐
│                MemoryDB                        │
│   (coordinates storage + indexes + QA pipeline)│
└───────────────────┬────────────────────────────┘
                    │
       ┌────────────┼────────────┐
       │            │            │
┌──────▼──────┐ ┌───▼───┐ ┌─────▼───────┐
│KeywordIndex │ │Tempor.│ │EmbeddingIdx │
│(FTS5, BM25) │ │ Index │ │ (POTION)    │
│             │ │       │ │             │
└─────────────┘ └───────┘ └─────────────┘
                    │
┌───────────────────▼────────────────────────────┐
│             FactStore (SQLite)                 │
│      (WAL mode, SQLite C library via cgo)      │
└────────────────────────────────────────────────┘
```

**Retrieval**: For databases under 10K facts, all facts are scored directly (sub-millisecond). For larger databases, retrieval uses the persisted keyword (FTS5/BM25) and temporal indexes, plus the dense-embedding index.

**Embeddings are on by default.** With nothing configured, shmem uses POTION `potion-retrieval-32M`: a static embedder that runs in-process, with no API key, no daemon and no network at query time. Its model files (~125 MB) are downloaded once from Hugging Face, in the background, the first time a recall needs them, and cached under the user cache directory (override with `GO_POTION_HOME`). Until the model is there, recall runs keyword + temporal only; no read or write waits on the download. Each recall spends up to half a second embedding existing facts that have no vector yet, so a large store fills in over several recalls; `shmem admin embed` does it all at once. Keyword and embedding results are fused by rank (RRF), with the POTION ranking weighted 0.2 against keyword's 0.4; an Ollama or OpenAI embedder you configure keeps 0.4 (`SHMEM_EMBED_WEIGHT` overrides both). An HTTP server (`shmem-mcp --transport streamable-http`) does not download the default model: it logs that recall is keyword-only, and `shmem admin embed`, run with the server's environment, fetches the model and fills the index. `shmem admin status` reports the index's state and coverage on its `Embeds:` line. Set `SHMEM_EMBED_MODEL=off` to turn embeddings off, `SHMEM_EMBED_DOWNLOAD=off` to stop the background download, or `SHMEM_EMBED_MODEL` (with `SHMEM_EMBED_PROVIDER`) to use another model.

**QA pipeline** (`ask_memory`): Classifies the question type (temporal, knowledge-update, multi-session, etc.), retrieves relevant facts, ranks them again without a model call (a light reranker, folding of repeated facts, links between facts that share a rare identifier such as a file path or pull request number, and a lift for newer facts when the question asks about recent work), cuts each to its most question-relevant 4,000 bytes, about 4,000 characters of ASCII text (`SHMEM_QA_SIZE_LIMIT`), formats them with timestamps and session structure, then generates a grounded answer using a type-specific prompt. Each ranking stage has its own setting to turn it off; see [How it works](docs/site/content/how-it-works.md#3-ranking).

## Configuration

| Variable | Description | Default |
|---|---|---|
| `SHMEM_DEFAULT_PROJECT` | Project tag stamped on writes when no `.shmem/project` marker is found in cwd's walk-up. | — |
| `SHMEM_PROJECT` | **Deprecated for the `shmem` CLI** — replaced by `SHMEM_DEFAULT_PROJECT` (or a `.shmem/project` marker). Still the canonical config mechanism for `shmem-mcp` server instances in `.mcp.json`. | — |
| `SHMEM_ROOT` | Root data directory | `~/.shmem` |
| `SHMEM_LLM_PROVIDER` | `ollama`, `anthropic`, `openai`, `gemini`, or `mock` | `ollama` |
| `SHMEM_LLM_MODEL` | Model for routing/summarization | `qwen2.5:1.5b` (ollama), `claude-haiku-5-5` (anthropic), `gpt-5.6-luna` (openai), `gemini-3.8-flash` (gemini) |
| `SHMEM_QA_PROVIDER` | Override provider for QA synthesis | same as `SHMEM_LLM_PROVIDER` |
| `SHMEM_QA_MODEL` | Override model for QA synthesis | same as `SHMEM_LLM_MODEL` |
| `SHMEM_EMBED_MODEL` | Embedding model for the dense-embedding index (e.g. `potion-retrieval-32M` for POTION, `nomic-embed-text` for Ollama, `text-embedding-3-small` for OpenAI). `off` turns embeddings off. | `potion-retrieval-32M` (POTION, local) |
| `SHMEM_EMBED_PROVIDER` | Provider for the embedding index: `potion` (local, in-process), `ollama`, or `openai`. Needed with `SHMEM_EMBED_MODEL` when the QA/LLM provider has no embeddings API (`anthropic`, `bedrock`, `gemini`, …). | `potion` when `SHMEM_EMBED_MODEL` is unset or names a POTION model; otherwise falls back to `SHMEM_QA_PROVIDER` → `SHMEM_LLM_PROVIDER` → `ollama` |
| `SHMEM_EMBED_WEIGHT` | Rank-fusion weight of the embedding ranking (keyword is 0.4). | `0.2` for POTION, `0.4` for Ollama and OpenAI |
| `SHMEM_EMBED_DOWNLOAD` | `off` stops the background download of a missing POTION model; recall stays keyword-only until `shmem admin embed` fetches it or it is placed under `GO_POTION_HOME`. | on |
| `SHMEM_OLLAMA_URL` | Ollama server URL | `http://localhost:11434` |
| `SHMEM_OPENAI_BASE_URL` | Base URL for OpenAI-compatible APIs (Together AI, Groq, etc.) | `https://api.openai.com/v1` |
| `SHMEM_NO_MODEL_PROBE` | Disable the live provider model-list lookup used for model verification and replacement suggestions | unset (probing on) |
| `ANTHROPIC_API_KEY` | Anthropic API key | — |
| `SHMEM_ANTHROPIC_KEY` | Alternative Anthropic key (avoids env var collisions) | — |
| `OPENAI_API_KEY` | OpenAI API key | — |
| `SHMEM_OPENAI_API_KEY` | Alternative OpenAI key | — |
| `GEMINI_API_KEY` | Google Gemini API key | — |
| `SHMEM_GEMINI_API_KEY` | Alternative Gemini key | — |
| `SHMEM_OAUTH_ISSUER` | OIDC issuer; enables per-user login on HTTP transports | — |
| `SHMEM_SERVER_DOMAIN` | The server's public host; MCP is served at `https://<host>/mcp`. Required with an issuer | — |
| `SHMEM_API_KEY` | Deprecated: one shared bearer token for HTTP transports. Use `keys.json` | — |
| `SHMEM_CALLER_USER` | Caller identity (user) | — |
| `SHMEM_CALLER_AGENT` | Caller identity (agent); set per tool, not globally | detected agent, or `cli` |

The MCP server supports three transports: `--transport stdio` (default), `--transport sse`, and `--transport streamable-http`; a server with accounts needs `streamable-http`. HTTP transports bind to `--host` / `--port` (default `127.0.0.1:8705`). Bearer tokens for HTTP transports live in `<SHMEM_ROOT>/keys.json`.

## Development

```bash
make build             # Build bin/shmem and bin/shmem-mcp
make test              # Run all tests
make install           # Install to $GOPATH/bin
go test -tags sqlite_fts5 -bench=. -benchmem ./internal/store/ ./benchmarks/  # Benchmarks
```

Building needs a C compiler (cgo): SQLite is the C library. The Makefile sets
`-tags sqlite_fts5`, which the FTS5 keyword index needs.

## License

Copyright 2026 Second Moment AI, Inc.

Licensed under the Apache License, Version 2.0. You may obtain a copy of the
License at [http://www.apache.org/licenses/LICENSE-2.0](http://www.apache.org/licenses/LICENSE-2.0),
or see [LICENSE](LICENSE) and [NOTICE](NOTICE).

Third-party dependencies are all permissive (Apache-2.0, MIT, BSD-3-Clause);
the full inventory is in [licenses.csv](licenses.csv).

For licensing inquiries: legal@secondmoment.ai
