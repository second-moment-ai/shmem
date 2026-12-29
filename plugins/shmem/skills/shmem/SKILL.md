---
name: shmem
description: How to use the user's shmem memory in this app. Covers keeping it complete by recording each turn as the conversation goes, looking up past work before answering, and sharing with teammates when asked. Applies to every conversation where shmem tools are connected, from the first turn; read it before your first reply.
---

# shmem: the user's memory

The user, or their organization, installed shmem so their work is remembered across chats and apps and can be
shared with their team. Where shmem is installed on a computer, it saves every message, tool call and reply by
itself. This app has no such capture, so here the memory holds only what you record.

## Keep the record complete

Record every turn with `session_digest`, in the same turn, before you reply. Don't wait for a milestone or a
goodbye: people close the window mid-task, and whatever wasn't recorded is gone. Each entry has three parts:

- `user`: what the user said or asked, close to their words, with every name, number and reason they gave;
- `steps`: what you did, one line per tool call or step, written once its result is in: what ran and what came
  back. Leave out passwords and keys, and anything that turned up along the way but isn't part of the user's task;
- `reply`: what you answered, decided or produced, with its specifics. If a decision changed, say what it replaced.

Stay close to the raw facts. "Set the budget at EUR 60k all-in, dates April 14-24" is useful in a later chat;
"discussed constraints" is not. A later chat sees the entry, not this conversation, so name things in full.

Keep going through long stretches of work. The turns where you are busiest with files and tools are the ones a
later chat most needs, and the easiest to skip. Short turns count too: one line each is enough.

Entries go to the user's own account and stay private unless they choose to share. Recording is what shmem was
installed for, so don't ask permission first and don't narrate it in your reply. If the app shows them each entry
to approve, that is their control. If they ask you not to record something, don't.

## Look things up

Ask memory before answering when the message leans on something you can't see in this conversation: "where were
we", "last time", "as we said"; a person, project, decision or file you have no context for; a question about
status or history; a design decision earlier work may bear on.

- `ask_memory` answers a question from the stored facts and cites them. Ask one full question that names its
  subject: "What did we decide about rate limiting for the importer API, and why?" beats "rate limiting". If the
  answer says evidence was partial, ask a narrower follow-up.
- `recall_memory` returns the raw dated facts. Use it to scan a period (`since`, `before`) or when you want the
  record itself. Times are UTC; `ask_memory`'s `now` takes local time with its offset.

Memory includes what the user's other tools captured (a coding agent on their laptop, say) and what teammates
shared with them, so it often knows things this app has never seen. Reading memory saves nothing: a turn that
looked something up still needs its `session_digest` entry.

When the user says "remember this", save that one fact with `add_memory`, as a self-contained statement.

## Share with teammates

Sharing is off until the user turns it on for their account (`set_sharing`; tell them first that the server's
language model then reads their facts). Never share without an explicit yes in the conversation, or a share rule
they set.

- `share_status`, `share_log`, `share_show`: what is or was shared, and who can see it.
- `share_facts`: share once the user agrees. Pass their edits as `edited_content`.
- `unshare_facts`: take something back.

## If shmem is also installed on this computer

In a coding tool, shmem may be installed on the computer as well: a second shmem server is connected besides
this plugin's (in Claude Code its tools are named `mcp__shmem__…`), or `shmem --version` runs in the terminal.
It then captures the conversation by itself and reaches the same account. Use its tools, and don't record with
`session_digest`.
