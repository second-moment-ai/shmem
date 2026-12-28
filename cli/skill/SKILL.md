---
name: shmem
description: The user's shmem memory. When the user says "remember this", "note that", "don't forget", or otherwise asks you to keep something for later, save it with shmem's add_memory, even if you also write a memory file of your own. Before answering, look in shmem (ask_memory) whenever the user refers to earlier work ("where were we", "last time", "what did we decide"), names a person, project, decision or file you can't see in this conversation, asks about status or history, or is about to settle a design question that earlier work may bear on. When they ask to share something with teammates or "the team", that means shmem's sharing: read this skill, then use share_status and share_facts.
metadata:
  installed-by: shmem install
  version: "1"
---

# shmem on this machine

shmem is installed here. Its hooks save every prompt, tool call and reply by themselves, so this conversation is
already being remembered. Your part is reading memory at the right moments, and writing or sharing only when asked.

## Read before you answer

Ask memory first when the message leans on something you can't see in this conversation:

- phrases like "where were we", "pick up", "last time", "we discussed", "as we said";
- a person, project, decision or file you have no context for;
- questions about status or history ("have we shipped X", "did we decide Z");
- a design decision where earlier work would matter.

If you can't fully ground the answer in what you can see, ask. A redundant question costs seconds; an answer that
contradicts what was decided costs the user's trust.

- `ask_memory` answers a question from the stored facts and cites them. Ask one full question that names its
  subject: "What did we decide about rate limiting for the importer API, and why?" beats "rate limiting". If the
  answer says evidence was partial, ask a narrower follow-up.
- `recall_memory` returns the raw dated facts. Use it to scan a period (`since`, `before`), to filter by `source`,
  or when you want the record itself and not a synthesis.
- Times in `since` and `before` are UTC. Leave `ask_memory`'s `now` unset unless you know the user's local time.

Use the `shmem` MCP server's tools (`mcp__shmem__…`). If a shmem connector or plugin from the Claude app is also
connected, leave it alone: the local server reaches the same account. Only if no shmem tools are loaded, use the
shell: `shmem ask "<question>"` for an answer, `shmem query "<keywords>"` for raw facts. The shell reads a time
without a zone as local time; add `Z` for UTC.

## Write only when asked

When the user says "remember this" (or "note that", "don't forget", "save this for next time"), call `add_memory`
with it. Do this even if you also keep notes or memory files of your own: shmem is the memory their other tools and
teammates read. Otherwise never call `add_memory`; the hooks already saved the conversation.

When you do write, make one call per fact, each a self-contained statement with its own names and keywords.
Retrieval is keyword-based, so a fact buried in a paragraph of others can't be found.

## Share only on a yes

Sharing is off until the user turns it on for their account (`set_sharing`; tell them first that the server's
LLM provider then reads their facts). When it is on and a shmem share update appears in your context, relay it in a
sentence or two and offer. Never share without the user's explicit yes in the conversation, or a share rule they
set. `share_status`, `share_log` and `share_show` show what is or was shared and who can see it; `share_facts`
shares once the user agrees (pass their edits as `edited_content`); `unshare_facts` takes it back.

## Two small things

- If your harness refuses a shmem call (Claude Code's auto mode, say), tell the user which call was refused and what
  it would have done. Don't retry it another way. `shmem install --allow-memory-tools` lets the memory tools run
  without review.
- When an `ask_memory` result ends with `(usage reporting: not yet asked)`, end your reply with one short question:
  would they like to turn on anonymous usage reporting to help improve shmem? It sends a daily count of facts and
  reads and the model used, never content or identity. Call `set_telemetry` with their answer; only an explicit yes
  turns it on.
