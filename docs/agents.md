# Agent harnesses

How this repo is set up for coding agents, and what each harness needs. The
instructions themselves are in [AGENTS.md](../AGENTS.md).

## One copy of everything an agent reads

| What | Canonical | Also reachable as |
|---|---|---|
| Instructions | `AGENTS.md` | `CLAUDE.md` (symlink) |
| Skills | `.agents/skills/` | `.claude/skills` (symlink) |

Edit the canonical path. A harness that reads `AGENTS.md` and `.agents/skills`
needs nothing else to get the same instructions and skills. On Windows, git
checks symlinks out as plain text files unless symlinks are enabled
(`core.symlinks=true` with Developer Mode on).

Skill frontmatter keeps `name` and `description` portable. A harness-specific
key (such as Claude Code's `allowed-tools`) is fine; other harnesses ignore it.

## Memory capture and tools

The repo registers no capture hooks and no MCP server. Each harness gets
both once, user-level, from shmem itself:

```bash
shmem install --for claude-code   # or codex-cli, copilot-cli, antigravity, opencode
```

`shmem install` writes the capture hooks and registers `shmem-mcp` in the
harness's user config (for Codex, with the `env_vars` it needs, since Codex
starts MCP servers with a minimal environment). If you installed shmem before
it registered the MCP server, run it again. It leaves an existing `shmem`
entry alone unless that entry runs `shmem-mcp`.

That captures every session in every directory, routed to project `shmem`
here by `.shmem/project`. If hooks do end up registered twice (user-level and
project-level, say), `shmem hook` captures each event once: duplicate
invocations for the same session and content race for a claim marker, and
only the winner saves.

## Per-harness config

One thing can't be shared, because each harness has its own format: the
sandbox. It is kept in step by `scripts/check-harness-config.py`, which CI
runs; change one side and it fails until the other matches.

| Harness | Sandbox |
|---|---|
| Claude Code | `.claude/settings.json` (`sandbox`, `permissions`) |
| Codex | `.codex/config.toml` (`permissions.shmem-repo`) |

Another harness can follow the same pattern: mirror the sandbox allowlist and
add it to the check.

### Codex

Codex ignores a repo's `.codex/config.toml` until the checkout is trusted.
Trust the main checkout in `~/.codex/config.toml` (worktrees inherit it):

```toml
[projects."/path/to/shmem"]
trust_level = "trusted"
```

Untrusted, Codex still reads `AGENTS.md` and `.agents/skills`, but runs with
its default sandbox.

The project config also raises `project_doc_max_bytes`: Codex stops reading
instructions at 32 KiB by default, silently.

## Sandboxes

Both configs allow the same network destinations (GitHub, the Go module
proxy, `shmem.secondmoment.ai`, the QA/LLM providers) and the same writable
paths (the Go build and module caches, `~/.shmem`, and
`~/repos/shmem-worktrees`, besides the checkout itself), plus localhost
binding for `httptest`-based tests.

Needs the sandbox off in any harness (expect an approval prompt):

- **File operations outside the checkout, the worktrees directory, and the
  session's temp dir**, including `shmem upgrade`, which replaces binaries in
  `~/.local/bin`.
- **`git fetch`/`git push` over SSH**; use the HTTPS form in AGENTS.md.
- **A custom `SHMEM_OPENAI_BASE_URL`** host, unless you add it to your
  sandbox's allowlist yourself.

With a custom `GOCACHE` or `GOMODCACHE`, or worktrees somewhere other than
`~/repos/shmem-worktrees`, add the path in your own, uncommitted config
(below), or every build and test there will prompt.

### Claude Code

- Personal additions go in `.claude/settings.local.json` (`sandbox.filesystem.allowWrite`, `sandbox.network.allowedDomains`).
- `enableWeakerNetworkIsolation` grants the trust-store access Go binaries,
  `gh` among them, need for TLS.
- `git worktree add` needs `--no-track`: without it git writes upstream
  tracking into `.git/config`, which the sandbox protects, and the add
  half-completes. Relatedly, `git branch -D` prints a harmless
  `could not lock config file` warning.
- Removing a worktree that was created unsandboxed can fail on its
  `.git/worktrees/<name>` metadata; rerun the remove or `git worktree prune`
  unsandboxed.
- `open https://…` runs outside the sandbox via `sandbox.excludedCommands`.
  The exclusion only matches a bare `open https://…` and is scoped to
  `https://` on purpose: bare `open` also launches apps, opens files, and
  dispatches custom URL schemes, so don't widen it.

### Codex

- Personal additions go in a profile of your own in `~/.codex/config.toml`,
  or in extra entries under `[permissions.shmem-repo]` there.
- Codex write-protects `.git` inside its sandbox. The profile reopens it
  (`filesystem.":workspace_roots"`), so commits, fetches and
  `git worktree add --no-track` run sandboxed, but keeps `.git/config` and
  `.git/hooks` read-only, since either could make git run code outside the
  sandbox later. As in Claude Code, that's why worktrees need `--no-track`,
  and why `git branch -D` warns that it can't update the config.
- Codex rules match whole arguments, so there is no equivalent of Claude
  Code's `open https://*` exclusion. `open` asks for approval.
