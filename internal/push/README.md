# Push injection (experiment)

shmem tells a running Claude Code agent something from memory it did not
ask for, but only when the agent is about to break a recorded constraint,
reverse a recorded decision, or rely on something memory shows has
changed. Everything else stays quiet.

This branch is an experiment kept current with `main` but not merged into it. It is
off unless `SHMEM_PUSH=on`.

## Try it

```bash
git fetch origin push-inject && git checkout push-inject
make build                                # bin/shmem, version string ends in the branch commit
cp "$(command -v shmem)" ~/shmem.release  # keep the release binary
cp bin/shmem "$(command -v shmem)"
echo 'SHMEM_PUSH=on' >> ~/.shmem/.env
```

Restart Claude Code. Your existing hooks drive it; there is nothing to
reinstall. The judge uses your configured shmem LLM (`SHMEM_LLM_PROVIDER`),
so each check sends the current prompt or tool use and up to 12 recalled
facts, teammates' shared facts among them, to that provider; once a session
it also sends the titles of up to 15 recent shares.

`SHMEM_PUSH_EVERY` (default 8) sets how many tool uses pass between checks.

To turn it off, delete the `SHMEM_PUSH` line. To go back to the release,
run `shmem upgrade` or copy `~/shmem.release` back.

## What happens

1. A new prompt, or every Nth tool use, starts `shmem hook push-check` in
   the background. It recalls facts for that activity from the session's
   project and asks the model whether any of them should interrupt.
2. At most two notes a check go to `~/.shmem/push/<session>.queue.json`.
   A fact is pushed to a session once.
3. The next UserPromptSubmit or PostToolUse hook hands the queue to the
   agent as `additionalContext`, one line per note with a note id and the
   source fact id. Hooks only read a file; no model runs inside them.
4. Each delivered note is appended to `~/.shmem/push/delivered.jsonl`.

Teammates' shares count as memory here. The check's scope is the one
`shmem ask` uses from the session's directory: the project plus the shared
spaces this machine mirrors. A second recall looks only at the last 14 days
so a recent share isn't crowded out, and the judge sees up to 4 teammates'
facts labelled with who shared them. A share that contradicts what the
agent is doing becomes an ordinary interrupt that names the teammate.

Once a session, the first check may also queue a `shares_digest` note: the
titles of up to 3 shares made since the last digest that bear on the task.
Shares are first matched by recall, then a model picks the ones about the
same component, decision or experiment, and usually picks none. It is its
own kind so its used rate is measured separately from the interrupts.

## Reporting back

Send `~/.shmem/push/delivered.jsonl` (it holds note text, so look at it
first) along with which notes helped, which were wrong, and which were
noise. The measure we care about is how often the agent acts on each kind
of note; kinds that rarely get used will be cut.

## MCP-only clients

A client connected only over MCP (no hooks) gets the same check in the
results of shmem's own tools, on a server run with `SHMEM_PUSH=on`:

- `recall_memory` and `ask_memory` check the query, alongside the read.
- `session_digest` checks the facts it just recorded, so a decision that
  clashes with memory is flagged in the turn it was made.

Candidates and judge are the hook's (`collab.PickCandidates`,
`collab.Judge`). A check is bounded by `SHMEM_PUSH_MCP_TIMEOUT`
(default 4s) and fails open: an error or a late judge adds nothing.
`SHMEM_PUSH_MCP=off` turns this off alone. A fact is pushed to an MCP
session once, and facts the session itself digested are never
candidates.

Where a client supports the MCP Events extension, a hosted server with
`SHMEM_PUSH=on` also advertises it and answers `events/list` and
`events/poll` for `shmem/team_share`: a teammate's share arriving in the
caller's memory (`SHMEM_PUSH_EVENTS=off` turns this off alone). See
`mcpserver/push_events.go` for what is and isn't implemented.
