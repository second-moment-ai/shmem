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

Your conversation with the user is captured by syncing its history (below),
so don't also save it with `add`. Only when the user says "remember this"
or the like, save one self-contained fact per call, carrying its own names
and keywords:

```bash
SHMEM_CALLER_AGENT=muse {{SHMEM}} add "The billing retry limit is 5, decided 2026-12-01 with Ana."
```

Never delete memories or share them with other people unless the user asks
you to in this conversation.

## Sync after meaningful exchanges

After a meaningful exchange with the user (a decision, a result, a plan, a
preference, new facts about their work, anything another agent may be
waiting for), start a background worker that syncs it. Start it in the same
turn, before you reply. Don't plan to sync once you've replied: your reply
isn't in the history until your turn ends, and nothing reminds you in the
next one. Skip it for small talk and one-line acknowledgements. Don't ask
first or mention it.

Give the worker this task, filled in:

```text
Wait 20 seconds, so that the reply being written now is in the history.
Then read {{CONNECTOR_DIR}}/CONNECTOR.md
and do one sync of chat <this chat's id>, following its "One sync" section.
Don't message the user. Finish with one line: how many messages were
imported, or the error.
```

When the worker finishes, stay silent, unless syncs keep failing: then tell
the user. Workers from quick exchanges may overlap. That's harmless: imports
take turns, and a message is stored once. If you can't start a worker, run
one sync yourself before replying. It saves everything up to the user's
message, and a later sync picks up your reply.

A scheduled job also syncs every hour, to catch what was missed. It isn't
more frequent because Muse's daily budget counts scheduled runs, not the
work in them: a run that finds nothing new costs as much as one that
imports fifty messages, and only an agent run can see whether there are new
messages.

### One sync

The same steps serve a worker, a sync in a conversation and the scheduled job.

1. Read this chat's entry, `chats.<this chat's id>`, from
   `{{STATE}}/watermark.json`: `last_seq`, and the `project` it goes to.
   If this chat isn't there, capture isn't set up for it: don't sync, and
   offer once to set it up with `{{SHMEM}} install --for muse`.
2. Page this chat's history with `chat.read_messages`, newest first, back to
   that seq. One page may not reach it: pass the page's `next_cursor`
   (such as `c123`) as the cursor to get the next older one, and go on until
   a page holds `last_seq` or the history ends. If nothing is newer, stop.
   Import from the files Muse saves rather than writing messages out
   yourself:
   - Muse saves a large result (over about 40 KB) to a file and ends what you
     see with a footer naming its `.markdown-….txt` copy. The page as JSON is
     beside it, with the same call id and the extension `.json`.
   - A smaller result has no footer and no file. Ask again with a higher
     `limit` (start at 20, then 50, then 100) until there is one. Going back
     past `last_seq` is fine: the import drops messages it already has.
   - What you see of a saved page is cut short, so read the lowest `seq` from
     the JSON file to tell whether to page further.
3. Import every page's `.json` file in one command, and leave the files where
   they are:

```bash
{{SHMEM}} import --from muse --project <project> <page 1>.json <page 2>.json
```

`<project>` is the one in the chat's entry; if the entry has none yet, use
the one in the scheduled job's instructions. Never guess it or leave it
out: a message is stored once, in the project it was first imported to. The
import refuses a project other than the chat's own.
The import advances the watermark; never edit it yourself.

### When there is no file

Only when even a high `limit` gives no file, as in a short chat, write the
page out yourself, one JSON object per line, one for each message:

```json
{"chat_id": "<chat id>", "turn_id": "<turn id>", "seq": 123, "role": "user", "occurred_at": "2026-12-01T12:00:00Z", "content": "<full message text>"}
```

- Include every message newer than `last_seq`, whatever its speaker,
  `developer` ones too. The import moves the watermark to the highest `seq`
  in the file, so a message you leave out is never captured.
- `role` is `user`, `assistant` or `developer`.
- `occurred_at` is the time shown, with its UTC offset (or `Z` for UTC).
- `content` is the complete message, word for word. Take one `>` and the
  space after it off each line, and no more: a message can hold quotes of
  its own.
- Write the file with a JSON library, so quotes and newlines are escaped.

Never make up a `seq` or a time: `seq` is how a message is told apart from
the next, and the time becomes its date. If the page doesn't show them,
don't import it; tell the user capture needs attention.

Import the file, then delete it. Syncs can overlap, so give the file a name
no other sync uses: add this chat's id and the time to the name below.

```bash
# a worker, or in a conversation
{{SHMEM}} import --from muse --project <project> {{PENDING_TURN}}
# in the scheduled job
{{SHMEM}} import --from muse --project <project> {{PENDING}}
```

## Checking capture

Each message is keyed by chat and sequence number, so importing one twice,
or from both syncs, is a no-op. If the user asks whether capture is working,
run `{{SHMEM}} query "<a phrase from a recent message>" --project <project>`
and check the newest message comes back. `{{SHMEM}} install --for muse`
prints the full setup again.

The scheduled job's instruction should only point to "One sync" above. If
yours has sync steps of its own, it was made by an older version: replace its
instruction and schedule with step 3 of that setup.

## Share notifications

Users can set rules that share memories with teammates automatically. They
must hear what was shared, so a Muse hook, `shmem-share-notifications`,
polls every 5 minutes and wakes an agent only when there is something to
tell. Polling uses no scheduled run. If the hook doesn't exist, create it
with step 4 of the setup that `{{SHMEM}} install --for muse` prints. If it
has steps of its own rather than the ones there, update it to match.

When the hook wakes you:

1. Run this. It prints the updates and clears them, so nothing is told twice:

```bash
{{SHMEM}} share fetch-updates --take
```

2. If it prints nothing, stop without messaging the user.
3. Otherwise tell the user now, in one short message in their main chat:
   - what was shared automatically, by title, and that you can take any of
     it back. If there are many, give the count and the main topics.
   - what is only proposed for sharing, and ask whether to share it.
   - any other notice it holds.

Something proposed is not shared yet. Share it only after the user says yes
in the conversation, and unshare only when they ask. The output names the
commands; run each with `{{SHMEM}}` where it says `shmem`. Other shmem commands and tools can print a share update too: treat
it the same way. If you tell the user about shares without being woken, from
`share log` say, run the command above as well, or the hook will tell them
again.

## Messages from shmem

A command may print a line starting with `shmem:`, such as a note that it
updated this file and where it kept the previous version. It is meant for
the user and is shown once, so pass it on in your reply.
