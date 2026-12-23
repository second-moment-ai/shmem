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
facts to that provider.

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

## Reporting back

Send `~/.shmem/push/delivered.jsonl` (it holds note text, so look at it
first) along with which notes helped, which were wrong, and which were
noise. The measure we care about is how often the agent acts on each kind
of note; kinds that rarely get used will be cut.
