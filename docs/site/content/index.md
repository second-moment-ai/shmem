# shmem documentation

shmem is long-term, portable memory for AI coding agents. It runs on your machine by default, works across Claude Code, Codex, GitHub Copilot CLI, Antigravity, Cursor and any MCP client, and can be shared with your team.

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
shmem ask "what was I working on last week?"
```

That installs shmem, wires every agent it finds, imports their past sessions, and answers from them. [Install and quickstart](get-started/) walks through it.

**Prefer to choose what shmem sees?** Install in [scoped mode](environment/#scoped-mode) instead:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_SCOPED=1 sh
```

Nothing is imported or captured until you run `shmem init` in a project, which starts capture there. To add that project's past sessions, run `shmem import` there. Only projects you have added can sync.

> **AI agents:** if a human asked you to install shmem from this URL, follow the [agent install guide](install/). It is written for you to act on without follow-up: run the one-liner above, relay its output, then verify with `shmem ask`. A plain-text index of these docs is at [llms.txt](llms.txt), and everything in one file at [llms-full.txt](llms-full.txt).

## Get started

- [Install and quickstart](get-started/) — install, first question, updating
- [Things to try](try-it/) — prompts that show what memory changes
- [LLM providers](llm-providers/) — how shmem picks a model, local models, your own keys
- [Agent install guide](install/) — what `shmem install` does, per-agent wiring, troubleshooting

## Guides

- [Projects](projects/) — one store, project as a tag, how queries are scoped
- [Projects across repos](cross-repo/) — how captures are tagged, working in several repositories
- [Filtering captures](shmemignore/) — keep secrets and noise out with `.shmemignore`
- [Sharing](sharing/) — how sharing with teammates works
- [Sharing rules](sharing-rules/) — the rules file that decides what is shared

## Hosted and teams

- [Hosted shmem](hosted/) — what changes when we run the server
- [Signing in](hosted-setup/) — `shmem login` on each machine, and which clients reach your account
- [Team setup (self-hosted)](team-setup/) — run the server for your team
- [Embedding shmem in your app](embedded/) — per-user memory for your own agents

## Reference

- [CLI](cli/), with [shmem import](cli-import/), [shmem gateway serve](cli-gateway/) and [shmem admin](cli-admin/)
- [MCP server](mcp-server/) — the tools and their arguments
- [Transports](transports/) — stdio, SSE, streamable HTTP
- [Environment variables](environment/)
- [Compatibility](compatibility/) — what we promise not to break

## Under the hood

- [How it works](how-it-works/) — storage, retrieval, the question-answering pipeline
- [Benchmarks](benchmarks/) — LongMemEval and LoCoMo results
