# shmem: long-term memory

shmem is the user's long-term memory: every conversation they've had with
their coding agents (Claude Code, Codex and others) and with you, kept on
this machine and, when they're signed in, synced with their shmem account
and the projects teammates share with them. Use it as you use your own
memory: before answering anything that refers to past work you can't see
in this conversation.

## When to reach for it

- The user refers to earlier work: "where were we", "last time", "what did
  we decide about…", "have we shipped…", a name, project, file or decision
  you have no context for.
- You're about to make a design or architecture choice that earlier
  decisions might constrain.
- The user asks what a teammate did, or about a project shared with them.

A redundant query costs a second; an answer that contradicts what the user
already decided costs their trust. When unsure, ask.

## How

`ask` for an answer, `query` for the raw facts behind one:

```bash
SHMEM_CALLER_AGENT=muse {{SHMEM}} ask "what did we decide about the billing retries?"
SHMEM_CALLER_AGENT=muse {{SHMEM}} query "billing retries" --since 7d
```

`ask` synthesizes an answer with cited sources. `query` returns timestamped
facts, newest context first; use it to scan recent work or check a detail.
Both take `--project <name>` to look in one project (`{{SHMEM}} project list`
names them); by default they search the current project and everything the
account shares in.

### The MCP tools

The same memory is an MCP server, `shmem-mcp`. You reach it through one
command rather than a connection, with the full tool surface: sharing,
groups and projects as well as memory.

```bash
{{SHMEM_MCP}} tools                                  # every tool, one line each
{{SHMEM_MCP}} call ask_memory '{"question":"what was I working on last week?"}'
{{SHMEM_MCP}} call recall_memory '{"query":"billing retries","since":"7d"}'
```

Arguments are a JSON object; pass `-` to read it from stdin when it's long.
Times in `since` and `before` are UTC; `ask_memory`'s `now` takes your local
time with its offset (`2026-12-01T20:00:00-05:00`), so "today" in its answer
is the user's today.

## Saving

Your conversation with the user is captured by the shmem capture job, so
don't save it again. Only when the user says "remember this" or the like,
save one self-contained fact per call, carrying its own names and keywords:

```bash
SHMEM_CALLER_AGENT=muse {{SHMEM}} add "The billing retry limit is 5, decided 2026-12-01 with Ana."
```

Never delete memories or share them with other people unless the user asks
you to in this conversation.

## Capture

The capture job pages this chat's history and imports new messages:

```bash
{{SHMEM}} import --from muse --project <project> ~/.shmem/muse/pending.json
```

It reads Muse's history pages as they come back from the API. Each message is
keyed by chat and sequence number, so importing one twice is a no-op. If the user asks whether capture is working, run
`{{SHMEM}} query "<a phrase from a recent message>" --project <project>`
and check the newest message comes back. `{{SHMEM}} install --for muse`
prints the full setup again.
