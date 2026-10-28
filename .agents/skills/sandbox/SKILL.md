---
name: sandbox
description: Set up a self-contained shmem sandbox for testing the current branch without touching the production ~/.shmem used by the installed release. Use when the user asks to test in-progress work, try the current branch, or wants a dev/test shmem instance.
---

# shmem dev sandbox

Creates a self-contained sandbox directory holding everything needed to test
the current branch: an isolated data root (`.shmem/`), the branch binaries
(`bin/`, symlinked to the repo's build output), a virtualenv-style `env.sh`,
and wiring for Claude Code (`.mcp.json` + `.claude/settings.json`) and Codex
(`.codex/config.toml`). Multiple sandboxes coexist — one per
branch/worktree — and the installed release, plus the agent hooks that call
it from anywhere else, keep using `~/.shmem`.

## Steps

1. **Pick the sandbox directory.** Use the directory the user named, or let
   the script default to `~/.shmem-sandboxes/<current branch>`. Never point a
   sandbox at `~/.shmem` (the script refuses this too). For sandboxes of
   several branches at once, run the script once per worktree — each
   sandbox's `bin/` tracks the checkout it was created from.

2. **Ask about seeding.** Do not seed facts by default. Before running the
   script, ask the user whether they want real-looking facts in the sandbox:
   - **No seed** (default) — empty sandbox.
   - **Import agent history** (`--seed claude-code` or `--seed codex-cli`,
     optionally `--since YYYY-MM-DD`) — realistic facts with real timestamps
     and sources; best for a controlled, smaller dataset.
   - **Snapshot production DB** (`--seed snapshot`) — a consistent
     `VACUUM INTO` copy of `~/.shmem/db/facts/shmem.db` plus
     `projects.json`; best for reproducing behavior seen on real data.

   Skip the question if the user already said what they want. If they want
   `shmem ask` to work against real LLM providers in the sandbox, offer
   `--copy-env` (copies `~/.shmem/.env` API keys); otherwise the sandbox
   defaults to ollama.

3. **Confirm how much to sandbox for Claude Code sessions** (`--hooks`),
   unless the user already said. Codex sessions always get `full`: Codex has
   no per-directory session env, so its hooks follow the activated shell.
   - `full` (default) — sessions launched in the sandbox dir are completely
     sandboxed: MCP tools and auto-save hooks all read/write the sandbox DB,
     and the hooks run the **branch** `shmem` binary (via a PATH prepend in
     the session env), so branch hook code is exercised too.
   - `data` — hooks write to the sandbox DB but run the installed release
     binary (tests branch MCP server code against sandbox data, with
     release-stable capture). The session's own `shmem` commands run the
     release too; use `$DIR/bin/shmem` to exercise the branch CLI.
   - `none` — only MCP tools touch the sandbox; hooks keep recording to
     production (`~/.shmem`, or your exported `SHMEM_ROOT`) as usual, and so do `shmem` commands the agent
     runs in that session.

4. **Run the script** from the repo:

   ```bash
   .agents/skills/sandbox/setup-sandbox.sh [--seed none|claude-code|codex-cli|snapshot] \
       [--since YYYY-MM-DD] [--copy-env] [--hooks full|data|none] [--wipe] [DIR]
   ```

   It builds `bin/shmem` / `bin/shmem-mcp` via `make build`, lays out the
   sandbox, seeds if requested, and finishes with a `shmem admin status`
   smoke test. Only pass `--wipe` (deletes an existing sandbox) when the
   user explicitly wants a fresh start.

5. **Report back** with one simple flow: open a new shell, `cd DIR`,
   `source env.sh` — then run shmem commands, `claude`, or `codex` from
   there; everything in that directory is sandboxed. Close the shell (or
   `shmem_deactivate`) when done. Mention that the first Claude Code session
   asks to approve the project's `shmem-dev` MCP server, and that Codex
   needs the directory trusted once (the script prints the lines to add). (Technically an
   activated shell sandboxes `shmem` anywhere and the agents only need the
   cwd, but present the single stay-in-the-directory flow — it's simpler.)

## Sandbox layout and how isolation works

```
<DIR>/                        # default ~/.shmem-sandboxes/<branch>
  .shmem/                     # isolated data root — SHMEM_ROOT for everything below
  bin -> <repo>/bin           # branch binaries; `make build` in the repo refreshes them
  env.sh                      # source = activate this shell; shmem_deactivate = restore
  .mcp.json                   # Claude Code: shmem-dev MCP server (DIR/bin/shmem-mcp, SHMEM_ROOT)
  .codex/config.toml          # Codex: shmem-dev MCP server, your shmem servers off (needs trust)
  .claude/settings.json       # Claude Code session env: SHMEM_ROOT and PATH, per --hooks
```

- `SHMEM_ROOT` scopes the facts DB, projects, `.env`, ignore rules, groups,
  and remotes — the whole data plane.
- The user-level hooks invoke bare `shmem` and honor `SHMEM_ROOT`, so the
  session env alone redirects their data; the PATH prepend (`--hooks full`)
  additionally makes them resolve to the branch binary. Every level sets
  both variables: a session launched from the activated shell inherits its
  sandbox `SHMEM_ROOT` and PATH, and only a settings value overrides that.
  Settings env values are literal (no `$PATH` expansion), so the script
  bakes in the generating shell's PATH, minus the sandbox's `bin/` —
  regenerate if that PATH goes stale.
- The MCP server is labeled `SHMEM_CALLER_AGENT=claude-code-sandbox` or
  `codex-cli-sandbox` (never `SHMEM_CALLER_USER`, which belongs in
  `~/.shmem/.env`).
- Codex gets the MCP server from `.codex/config.toml`, which also switches
  off every shmem server in your user-level Codex config (found with
  `codex mcp list --json` when the script runs; they would read production
  `~/.shmem`). Codex reads project config only in a trusted directory, so
  trust the sandbox once, as the script prints; `env.sh` warns on
  activation if Codex isn't using the sandbox's server or would still reach
  another shmem server (re-run the script after adding one). Codex hooks
  stay user-level and inherit the activated shell's `SHMEM_ROOT` and PATH
  prepend; don't add project hooks, which would stack on them.
- Generated files are owned by the script; existing differing copies are
  backed up as `.bak` on regeneration.

## Constraints

- Never copy `remotes.json` into a sandbox: a sandbox syncing to the user's
  real remote would push test facts into it. Sandboxes are local-only by
  default; configuring a remote in one is only appropriate for testing
  hosted mode against a disposable server.
- After code changes, `make build` in the sandbox's source checkout is
  enough — `bin/` is a symlink and hooks/CLI exec a fresh process per
  invocation, so they pick up the new build instantly. The long-running MCP
  server restarts itself in place at its next call when its binary is
  rebuilt or the sandbox's `.shmem/.env` changes. Only a change to the MCP
  server's registration (`.mcp.json`, `.codex/config.toml`) needs the agent
  session restarted (in Claude Code, `/mcp` reconnects).
- Never run `shmem init` inside a sandbox directory: the sandbox relies on
  the user-level hooks, and project-level ones would only stack on them.
- With `--hooks none`, a Claude Code session in the sandbox dir uses
  production `~/.shmem` for its hooks and its own `shmem` commands; only the
  sandbox MCP server, `env.sh`-activated shells outside that session, and
  explicit `SHMEM_ROOT=...` invocations touch the sandbox.
