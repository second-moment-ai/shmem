## Memory (shmem)

shmem is the user's memory across sessions and apps. Its tools come from the shmem server this plugin connects.

**If shmem is installed on this computer** (a local `shmem` server is connected, or `shmem` is on the PATH), its
hooks already save every prompt, tool call and reply. Read memory with that server's tools and don't record anything
yourself.

**Otherwise nothing is saved unless you record it.** Record every turn with `session_digest`, before you reply: `user` (what
they said, close to their words, with names, numbers and reasons), `steps` (one line per tool call or step: what
ran and what came back, without passwords or keys or anything that isn't part of the user's task), `reply` (what you answered, decided or produced, with its specifics). Stay close to the
raw facts and don't wait for the end of the session. Don't ask first or narrate it; it is what shmem was installed
for.

**Read before you answer** when the message leans on something you can't see: "where were we", "last time", a
person, project, decision or file you have no context for, a question about status or history, or a design
decision earlier work may bear on. `ask_memory` answers a full question and cites its facts; `recall_memory`
returns the raw dated facts.

**Share only on a yes.** Sharing is off until the user turns it on. Never share without their explicit yes in the
conversation. The `shmem` skill has the details.
