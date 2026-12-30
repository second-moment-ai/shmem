# Muse

Muse agents reach shmem the way they reach everything else outside their built-in tools: through a **custom connector**, a doc the agent reads plus commands it runs in its shell. `shmem install --for muse` writes that connector and starts capture setup. Muse saves your chat to memory through a capture job its agent creates, and it answers from the same memory as your coding agents.

## Set it up

Ask your Muse agent:

> Install shmem: run `curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh`, then `shmem install --for muse`, and follow the setup it prints.

The installer puts `shmem` and `shmem-mcp` on the machine Muse runs commands on. `shmem install --for muse` then does the following (a plain `shmem install` does the same when it sees Muse's runtime: its `HATCH_API_SOCKET` variable, or its `/opt/muse` and `/opt/hatch` directories together):

- writes shmem's connector to `~/workspace/custom-connectors/custom.shmem/` (`$MUSE_WORKSPACE/custom-connectors/` if set): `CONNECTOR.md`, which tells the agent when to reach for memory and how, and `connector.yaml`, which registers it with `include_in_prompt: true` so shmem appears in every conversation's connector list, as Gmail or Dropbox do
- creates `~/.shmem/muse/`, where the capture job keeps its state
- prints a setup block for the agent, with the steps install can't do itself: creating the capture job and the [share-notification hook](#share-notifications)

After an upgrade, shmem updates both connector files itself the first time it runs, and keeps the old versions in `~/.shmem/replaced/` ([After an upgrade](../environment/#after-an-upgrade)). It can't change the capture job or the hook, which belong to Muse. When their setup changes, shmem says so: ask your Muse agent to run `shmem install --for muse` again and follow the setup block.

## Capture

Muse has no hook that runs when you send a message, and keeps no transcript on disk. Its chat history lives on Muse's side, behind an API only the agent can page, and only the agent can create scheduled jobs. So the agent does the capturing, by running a sync at two times:

- **After each meaningful exchange**, as `CONNECTOR.md` tells it to. The agent starts a background worker, which waits until the reply is in the chat's history and then syncs. Syncing before the reply would miss it, and an agent has nothing to remind it afterwards.
- **On a schedule**, from a job it creates during setup, every hour by default. This catches anything the workers missed.

The job is hourly because Muse's daily budget counts scheduled runs, not the work done in them, and nothing outside an agent run can tell whether there are new messages. Every 5 minutes would be 288 runs a day, most finding nothing; hourly is 24. To change it, ask your Muse agent to reschedule the job. The job's own instruction only points to `CONNECTOR.md`, so when shmem updates the steps there, the job follows them.

Each sync does the following:

1. Page the chat's history, newest first, back to the last sequence number shmem recorded for it in `~/.shmem/muse/watermark.json`. If nothing is new, stop.
2. Find each page's JSON file. Muse saves a large result to disk, and the agent asks for enough messages at a time to get one. Only for a chat too short for that does the agent write the messages out itself, [one item per line](../cli-import/#from-muse), to `~/.shmem/muse/pending.json` (`pending-turn.json` for a worker), with the chat and time added to the name.
3. Run `shmem import --from muse --project muse-<chat name> <files>`, which saves the messages and then advances the watermark.

The importer ([`--from muse`](../cli-import/#from-muse)) reads Muse's history pages directly. It keys each message by chat and sequence number and dates it from the message itself, so overlapping pages or a sync that runs twice add nothing, and the memory shows when things were said, not when the sync ran. It skips Muse's `developer` items (scheduled-job deliveries, background handoffs, runtime notices), which share the history stream but aren't the conversation. On a signed-in machine, imported messages queue for push to your account, as a hook's capture does.

Each message is one fact, however long, so a fact never holds half a message. A sync needs no separate `shmem push`: the import pushes its own writes.

**Moving from an earlier capture script.** Before this importer, capture scripts rendered items to a transcript and imported it with `--from files` (which splits messages into chunks dated at import time) or `--from snapshot`. Those facts aren't keyed the way `--from muse` keys messages, so switching keeps the old copies alongside the new. To switch cleanly, delete the project (`shmem project delete muse-<chat name>`), delete `~/.shmem/muse/watermark.json`, and run the backfill from the setup block. Muse keeps a chat's full history, so nothing is lost.

## Share notifications

If you [share memories with teammates](../sharing/), shmem's rules can share things automatically, or propose them for you to approve. Your Muse agent tells you when that happens. During setup it creates a Muse hook, `shmem-share-notifications`, that checks every 5 minutes and wakes the agent only when there is something to tell you: what was shared and how to take it back, and what is waiting for your approval. Checking doesn't use Muse's budget of scheduled runs.

The hook is part of the standard setup, whether or not you share anything yet. It stays quiet until you're signed in and sharing is on.

## Reading memory

`CONNECTOR.md` teaches the agent to check memory before answering anything about past work it can't see, with `shmem ask` for an answer and `shmem query` for the facts behind it.

Muse doesn't turn an MCP server's tools into its own tools, so it can't attach `shmem-mcp` as a server. It reaches the full MCP tool surface (sharing, groups and projects included) through [`shmem-mcp call`](../mcp-server/#calling-tools-from-a-shell) instead:

```bash
shmem-mcp tools
shmem-mcp call ask_memory '{"question":"what did we decide about the billing retries?"}'
```

## Your account

Everything stays on the machine Muse runs on until you sign in. Run `shmem login` there (or ask Muse to, and open the link it gives you) to sync with your shmem account. Memory from Muse then reaches your other machines and the Claude app, and Muse can read projects your teammates share with you.
