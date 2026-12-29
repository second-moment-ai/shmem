# shmem

**[Website](https://shmem.secondmoment.ai/)** ·
**[Docs](https://shmem.secondmoment.ai/docs/)** ·
**[Quick start](https://shmem.secondmoment.ai/docs/get-started/)** ·
**[Blog](https://shmem.secondmoment.ai/blog/)**

Long-term memory for you and your coding agents. shmem saves every session in
Claude Code, Codex, and your other agents, and answers questions about that past
work with answers grounded in, and citing, what was actually said.

```
$ shmem ask "why did we switch the API from sessions to JWTs?"

The API has to stay stateless so it can scale horizontally behind the load
balancer, and server-side sessions would have needed a shared store. You chose
JWTs with short expiry and a refresh token instead [1], and moved the refresh
token into an httpOnly cookie after the XSS review [2].

Sources
  [1] Auth decision: JWT over sessions, API must stay stateless
      Feb 12 14:10 · api · github.com/acme/api
  [2] Refresh token moved to httpOnly cookie
      Mar 3 09:42 · api · github.com/acme/api
```

Your agents use the same memory through their own tools, so a new session
already knows what earlier ones decided.

## Results

On [LongMemEval](https://arxiv.org/abs/2410.10813)'s long-haystack set
(`longmemeval_s`: 500 questions, each buried in about 48 sessions of
distractors, so shmem has to find the evidence before a model can read it),
shmem answers **99.2%** correctly with Claude Fable 5.2, **98.4%** with Claude
Opus 5.6, **96.4%** with Claude Sonnet 5.6, and **92.0%** with Claude Haiku 5.5,
judged by Claude Sonnet 5 (as of 2026-12-21).

The [benchmarks page](https://shmem.secondmoment.ai/docs/latest/benchmarks/) is
the source for these numbers. It has the full leaderboard of eighteen
models, the oracle-corpus results that measure the answering model alone,
per-question-type breakdowns, accuracy-versus-cost and latency frontiers, and
LoCoMo.

## Key properties

- **Local first.** One SQLite database on your machine; no account, no service
  to run. Sign in only when you want the same memory on other machines or
  shared with teammates.
- **No vector database.** Retrieval fuses keyword search (FTS5/BM25), recency,
  and a small embedding model that runs in-process with no API key. An LLM is
  used only to write the answer.
- **Single binary.** Go, cross-platform, no runtime dependencies.
- **CLI first, MCP too.** Agents with a shell use `shmem ask` and
  `shmem query`. `shmem-mcp` serves the same memory to clients without one
  (Claude Desktop, Cursor) and to remote and team deployments.
- **Your choice of model.** Anthropic, OpenAI, Gemini, Bedrock, Vertex,
  OpenRouter, any OpenAI-compatible endpoint, a local Ollama model, or a
  signed-in Claude Code or Codex with no API key at all. With a
  [hosted account](https://shmem.secondmoment.ai/docs/hosted/), the server
  answers and you need none of them.

## Install

```bash
# macOS / Linux / WSL
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

That installs `shmem` and `shmem-mcp` and runs `shmem install`, which sets
everything up without asking questions. It connects every agent it finds
(Claude Code, Codex, GitHub Copilot CLI, Antigravity, OpenCode) with hooks that
save each session, imports the sessions they already have where it can read
them, and picks an LLM to answer with: an API key in your environment, a local
Ollama model, or your signed-in Claude Code or Codex.

**Prefer to choose what shmem sees?** Install in
[scoped mode](https://shmem.secondmoment.ai/docs/environment/#scoped-mode)
instead:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_SCOPED=1 sh
```

Nothing is imported or captured until you run `shmem init` in a project, which
starts capture there. To add that project's past sessions, run
`shmem import` there. Only projects you have added can sync.

**Have a hosted account?** This installs shmem and signs you in. The server
answers your questions, so no API key is needed:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_LOGIN=1 sh
```

Already installed? `shmem upgrade` updates in place.

**From a release archive** (to pin a version, or on a machine without network
access at install time): download your platform's archive from
[Releases](https://github.com/second-moment-ai/shmem/releases/latest). The
binaries are at the top level of the archive:

```bash
# VERSION: the release to pin. PLATFORM: darwin_arm64, darwin_amd64, linux_amd64, or linux_arm64
VERSION=0.3.47 PLATFORM=darwin_arm64
mkdir shmem-dl && cd shmem-dl
curl -fsSLO "https://github.com/second-moment-ai/shmem/releases/download/v${VERSION}/shmem_${VERSION}_${PLATFORM}.tar.gz"
tar xzf "shmem_${VERSION}_${PLATFORM}.tar.gz"
mkdir -p ~/.local/bin
install -m 0755 shmem shmem-mcp ~/.local/bin/   # or anywhere on your PATH
shmem install
```

On macOS, download with `curl` as above: an archive downloaded in a browser is
quarantined, and macOS then refuses to run the binaries. Windows archives are
`.zip`. Each release also carries `checksums.txt`, and its archives can be
checked with `gh attestation verify <archive> --repo second-moment-ai/shmem`.

**From source** (needs Go and a C compiler, since SQLite is linked through cgo):

```bash
git clone https://github.com/second-moment-ai/shmem && cd shmem
make install    # installs to $GOPATH/bin
shmem install
```

## Getting started

There is nothing else to set up. Work as you normally do: each session in a
connected agent is saved as it happens, wherever it runs.

Ask your agent about past work in plain language ("what did we decide about
retries last week?", "pick up where we left off on the importer"). The note
`shmem install` added to its instructions tells it when to check memory. Or ask from the shell:

```bash
shmem ask "what was I working on last week?"
shmem query --since 7d "migration"   # the matching facts themselves, no LLM
shmem dashboard --open               # browse, search, and ask in a browser
```

Your imported history is there from the first question.

When you want the same memory on your other machines or in the Claude app, or
want to share it with teammates, sign in:

```bash
shmem login
```

Memory is organized into projects. Imported history is tagged by the repo or
workspace it came from, and `shmem ask` searches all of it. To give a repo its
own project, so you can scope questions or share that repo's memory, see
[Projects](docs/site/content/projects.md).

More: [Get started](docs/site/content/get-started.md),
[things to try](docs/site/content/try-it.md),
[choosing a model](docs/site/content/llm-providers.md), and
[keeping secrets out of memory](docs/site/content/shmemignore.md).

## CLI

```bash
shmem ask "what did we decide about caching?"      # grounded answer with sources
shmem ask --here "..."                             # only this repo's project
shmem query caching -n 5                           # search facts
shmem query --since 7d --source user "deploy"      # filter by time and source
shmem add "We pin Postgres to 17 until the upgrade" # save a fact by hand
shmem query --ids "old mistake" | shmem delete --stdin
shmem import --from chatgpt                        # a ChatGPT export in ~/Downloads
shmem admin status                                 # setup check, counts, model
shmem config show                                  # resolved configuration
shmem login                                        # sync across machines
shmem upgrade                                      # self-update
```

The [CLI reference](docs/site/content/cli.md) covers every command.

## MCP server

`shmem install` already registers `shmem-mcp` with the agents it connects. For
other MCP clients, such as Claude Desktop or Cursor, add:

```json
{
  "mcpServers": {
    "shmem": {
      "command": "shmem-mcp",
      "env": { "SHMEM_CALLER_AGENT": "claude-desktop" }
    }
  }
}
```

The core tools are `ask_memory` (grounded answer), `recall_memory` (search
facts), `add_memory`, and `delete_memory`; the rest cover projects, groups, and
sharing. API keys belong in `~/.shmem/.env`, not in the client's config.

`shmem-mcp` also runs as a shared HTTP server for a team
(`--transport streamable-http`), with bearer tokens or per-user OIDC login. See
[MCP server](docs/site/content/mcp-server.md),
[transports](docs/site/content/transports.md), and
[team setup](docs/site/content/team-setup.md).

## Configuration

`shmem install` writes its choices to `~/.shmem/.env`, which both binaries
read; edit that file or set the variables in your shell. Most setups need at
most these:

| Variable | What it does |
|---|---|
| `SHMEM_PROVIDER` | LLM provider for answers: `anthropic`, `openai`, `gemini`, `bedrock`, `vertex`, `openrouter`, `ollama`, `claude-cli`, or `codex-cli`. `shmem install` picks one if unset. |
| `SHMEM_MODEL` | Model for that provider; each has a default. |
| `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY` | Provider keys. A `SHMEM_`-prefixed form of each (`SHMEM_ANTHROPIC_KEY`, `SHMEM_OPENAI_API_KEY`, …) takes precedence, so shmem can use a different key than your other tools. Bedrock and Vertex use the standard AWS and Google credentials. |
| `SHMEM_OLLAMA_URL` | Ollama server (default `http://localhost:11434`). |
| `SHMEM_OPENAI_BASE_URL` | Any OpenAI-compatible endpoint (Together AI, Groq, a local server). |
| `SHMEM_ROOT` | Where memory lives (default `~/.shmem`). |
| `SHMEM_EMBED_MODEL` | `off` turns off the local embedding index; retrieval is then keyword and recency only. |

The [environment variable reference](docs/site/content/environment.md) is the
complete list, including per-role models, retrieval tuning, server
authentication, and telemetry.

## How it works

Every turn of every session is stored as an immutable **fact**: its text, when
it was said, who said it (you, the agent, or a tool), and which project and
repository it came from. Facts live in a single SQLite database.

**Retrieval** fuses three rankings: keyword (SQLite FTS5 with BM25), recency,
and dense embeddings from POTION `potion-retrieval-32M`, a static embedding
model that runs in-process. Its files (~125 MB) download once, in the
background, the first time they're needed; until then recall is keyword and
recency only, and nothing waits on the download.

**Answering** (`shmem ask`, `ask_memory`) retrieves a budget of facts,
reranks them without a model call, trims each to its most relevant part, and
has the LLM answer from those facts alone, citing the ones it used.

[How it works](docs/site/content/how-it-works.md) goes through each stage and
its settings.

## Development

```bash
make build    # bin/shmem and bin/shmem-mcp
make test     # all tests
make install  # install to $GOPATH/bin
```

Building needs a C compiler (cgo), because SQLite is the C library; the
Makefile sets `-tags sqlite_fts5`, which the keyword index needs. See
[CONTRIBUTING.md](CONTRIBUTING.md) and [GOVERNANCE.md](GOVERNANCE.md).

## License

Copyright 2026 Second Moment AI, Inc.

Licensed under the Apache License, Version 2.0. You may obtain a copy of the
License at [http://www.apache.org/licenses/LICENSE-2.0](http://www.apache.org/licenses/LICENSE-2.0),
or see [LICENSE](LICENSE) and [NOTICE](NOTICE).

Third-party dependencies are all permissive (Apache-2.0, MIT, BSD-3-Clause);
the full inventory is in [licenses.csv](licenses.csv).

For licensing inquiries: legal@secondmoment.ai
