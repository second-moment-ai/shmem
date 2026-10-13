# Installing shmem (agent install guide)

> **You're reading this because a user pasted this URL to an AI agent and asked it to install shmem for them.** This page is structured for you, the agent, to act on without follow-up. Humans installing manually should use [Get Started](../get-started/) instead.
>
> If you can't complete a step from the page alone, the instruction will say so explicitly and tell you what to ask the user.
>
> **Terms:** installing shmem constitutes acceptance of the [Self-Hosted Software Terms of Use](/docs/self-hosted-terms). Since you're installing on the user's behalf, surface that link so they're aware.

## TL;DR

1. **Probe**: run `shmem status --json`. If `installed: true`, jump to [Step 3: Wire your agent in](#step-3-wire-your-agent-in).
2. **Install the binary**: the install script (`curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh`) is the recommended path on every supported platform (macOS, Linux, WSL).
3. **Wire yourself in**: detect which agent host you are, run `shmem install --auto`. This sets up hooks / MCP for the current host with sensible defaults.
4. **Pick a project**: from the user's current working directory, run `shmem init` to tag this project. Optional but recommended.
5. **Auto-detect importable history sources, ask the user, run the imports they consent to.** This is the load-bearing magic-moment step — shmem becomes powerful when it knows the user's past, not just the current conversation.
6. **Verify with the magic moment**: run a query that proves shmem can already retrieve across the user's actual history.

If any step fails, the troubleshooting section at the bottom tells you how to recover.

## What shmem is, in two sentences

shmem is a local-first long-term memory layer for AI agents. Every conversation you have with the user gets captured into a shared SQLite DB at `~/.shmem/db/`; any agent on the user's machine can query it with `shmem ask` / `shmem query` or via the MCP tools `ask_memory` / `recall_memory` / `add_memory`.

The pitch is *cross-agent context* — what the user discussed with Claude Code yesterday is recallable from Gemini CLI today. Your job during install is to make that immediate.

## Compatibility note

This guide targets shmem `>= 0.2.2`, which ships:

- `shmem install --auto` (the one-shot bootstrap dispatcher)
- `shmem status --json` (the existence probe)
- `shmem remote add` / `shmem push` / `shmem pull` (hosted-sync verbs, v0.2.0)
- `shmem config show` (effective config + provenance, v0.2.3)
- `shmem-install.sh` published at the documented URL

If `shmem install --auto` isn't available (very old binaries) or you want explicit control, the equivalent commands are `shmem init --for claude-code --global` / `--for codex-cli --global` / `--for gemini-cli --global`. Upgrade first if you can: `shmem upgrade` (or re-run the install script).

## Minimum toolchain

This guide assumes a Unix-like host with `tar` and one of `curl` or `wget`. Stripped containers (e.g. `ubuntu:24.04` from scratch) sometimes ship with none of these. If a fetch command fails with "command not found", install the missing tool first:

```sh
# Debian/Ubuntu
apt-get update && apt-get install -y curl
# Alpine
apk add curl
# RHEL/Fedora
dnf install -y curl
```

The install script is platform-uniform and works on macOS, Linux, and WSL.

## Step 0: Probe for an existing install

Before installing, check whether shmem is already on the system. The user may already have it set up via another agent.

```bash
shmem status --json
```

The expected output shape:

```json
{
  "installed": true,
  "version": "0.2.2",
  "db_path": "/Users/foo/.shmem/db",
  "default_project": "myproject",
  "configured_hosts": ["claude-code"],
  "fact_count": 12345
}
```

If the command fails with "command not found" or `installed: false`, proceed to [Step 1: Install the binary](#step-1-install-the-binary).

If `installed: true`, skip directly to [Step 3: Wire your agent in](#step-3-wire-your-agent-in) — the binary is already there; you just need to add yourself as one more configured host. **Do not re-run the installer**; it'll succeed but is wasteful and may confuse a user who already configured something custom.

## Step 1: Install the binary

Pick the first path that works for the user's OS.

### macOS or Linux (recommended)

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

The script detects OS + arch, reads the latest tag from the GitHub Releases API on the public `homebrew-tap` repo — that release is the single source of truth, and it is what each release publishes — downloads the matching tarball, and places `shmem` and `shmem-mcp` on `$PATH`. No sudo required if `~/.local/bin` is already on `$PATH`; otherwise it falls back to `/usr/local/bin` with sudo. Override with `SHMEM_INSTALL_DIR=...`; refuse escalation with `SHMEM_NO_SUDO=1`.

If the user is in a network-restricted environment, fall through to the manual tarball path below.

### Manual tarball (any platform)

1. Determine OS + arch: `uname -s` and `uname -m`. Map to one of `darwin_amd64`, `darwin_arm64`, `linux_amd64`, `linux_arm64`, `windows_amd64`.
2. Find the latest version tag at `https://github.com/second-moment-ai/homebrew-tap/releases` (the public release repo).
3. Download:
   `https://github.com/second-moment-ai/homebrew-tap/releases/download/v<version>/shmem_<version>_<os>_<arch>.tar.gz`
4. Extract and put `shmem` + `shmem-mcp` on `$PATH`.

### Windows

Windows is supported, but the install script is not. Use the manual tarball path with the `windows_amd64` build, or recommend the user run shmem under WSL2 where the Linux install script works.

### Verifying the install

```bash
shmem --version
```

Should print `shmem version <semver> (<commit>)`. If you don't see this, the install didn't land — stop and ask the user.

## Step 2: Detect your host

You probably already know which agent harness you are. If not, sniff the environment:

| Signal | You are |
|---|---|
| `$CLAUDECODE == "1"` | Claude Code (CLI) |
| `~/Library/Application Support/Claude/local-agent-mode-sessions/` exists and you're running inside it | Cowork (Claude Desktop's agent mode) |
| `$CODEX_HOME` set, or `~/.codex/sessions/` exists | OpenAI Codex CLI |
| `$GEMINI_CLI` set, or you're invoked by the `gemini` binary | Gemini CLI |
| `$CURSOR_TRACE_ID` or similar Cursor markers | Cursor |
| `~/.local/share/opencode/opencode.db` exists, or you're invoked by the `opencode` binary | OpenCode |
| Container started by nanoclaw / openclaw / etc. | self-hosted agent harness |
| Anything else | unknown — ask the user "Which agent are you running? I'll set shmem up for it." |

If you can't determine your host with confidence, **ask the user** rather than guessing. A wrong wiring is worse than a one-question pause.

## Step 3: Wire your agent in

Run the unified dispatcher with the host you detected:

```bash
shmem install --auto
```

`--auto` re-runs the host-sniff above and dispatches to the right wiring. If you want to be explicit (recommended when you know your host):

```bash
shmem install --for claude-code     # or: gemini-cli, codex-cli, opencode
```

Those four are the hosts shmem can wire unattended. **Cursor, Cowork, nanoclaw and OpenClaw need manual wiring** — `--for` will tell you so and link to their section below, rather than pretending to configure them.

What `install --for <host>` does, per host:

### Claude Code

`shmem install --for claude-code` (equivalent to `shmem init --for claude-code --global`) writes hook entries to `~/.claude/settings.json` so every Claude Code session captures user prompts, assistant responses, and tool uses to shmem. Adds `--caller-agent claude-code` to each hook command. Idempotent.

### Cowork

Cowork sessions run in a sandboxed ARM64 Linux environment. The working architecture uses the shmem CLI binary directly — not an MCP server daemon.

**Architecture: standalone binary + FUSE-mounted `~/.shmem`**

1. **Install the shmem binary** in the sandbox:

   ```bash
   # Inside a Cowork session
   ARCH=linux_arm64
   VERSION=$(curl -s https://api.github.com/repos/second-moment-ai/homebrew-tap/releases/latest | grep '"tag_name"' | sed 's/.*"tag_name"[[:space:]]*:[[:space:]]*"v\([^"]*\)".*/\1/')
   curl -fsSL "https://github.com/second-moment-ai/homebrew-tap/releases/download/v${VERSION}/shmem_${VERSION}_${ARCH}.tar.gz" \
     | tar -xz -C ~/.local/bin shmem
   ```

2. **`~/.shmem` is FUSE-mounted** — Cowork bridges `~/.shmem` to your Mac's real `~/.shmem/` via FUSE. Reads and writes to the SQLite database go through FUSE to your Mac's disk. The Mac-side shmem process handles remote sync; the sandbox does not push directly.

3. **Set caller identity per invocation** so sandbox writes are attributable:

   ```bash
   export SHMEM_CALLER_USER=evan@cowork-sandbox
   export SHMEM_CALLER_AGENT=cowork
   shmem ask "what were we working on?"
   ```

4. **Hooks are not wired** — auto-capture via `PostToolUse` / `Stop` hooks does not work in the Cowork sandbox (hook isolation). All memory operations are explicit CLI calls (`shmem ask`, `shmem add`, `shmem query`).

**Known limitation:** the queue-based push path (`shmem push`) fails from the sandbox because FUSE cannot service SQLite's schema-init transaction (`disk I/O error 2570`). This is benign — your Mac daemon handles the actual remote push automatically.

**Upgrading:** download a new release tarball and replace `~/.local/bin/shmem`. Version `0.2.x` binaries are backwards-compatible with the existing `~/.shmem` database.

### Codex CLI

`shmem install --for codex-cli` (equivalent to `shmem init --for codex-cli --global`) writes `~/.codex/hooks.json` with shmem's `UserPromptSubmit` / `PostToolUse` / `Stop` hooks. Also sets `[features] hooks = true` in `~/.codex/config.toml` (Codex requires this feature flag for hooks to execute). Adds `--caller-agent codex-cli` to each hook command. Appends the shmem memory section to `~/.codex/AGENTS.md` so Codex picks up the read-loop primer at session start (without it, hooks would capture writes but the agent has no textual nudge to call `shmem ask` / `shmem query`).

To restrict Codex's per-project routing without installing globally, run `shmem init --for codex-cli` inside the project directory instead. This writes `./AGENTS.md` and a `.shmem/project` marker, and idempotently ensures `~/.codex/hooks.json` is wired (Codex only reads hooks from the user-level file).

### Gemini CLI

`shmem install --for gemini-cli` (equivalent to `shmem init --for gemini-cli --global`) writes hook entries to `~/.gemini/settings.json` for `BeforeAgent` (user prompt capture) and `AfterAgent` (response capture). Note that Gemini's `timeout` field is in milliseconds, not seconds — we set 10000 (10s); don't normalize to 10. Appends the shmem memory section to `~/.gemini/GEMINI.md` so Gemini picks up the read-loop primer at session start.

Project-scoped variant: `shmem init --for gemini-cli` inside a project directory writes `./GEMINI.md` and a `.shmem/project` marker, while idempotently ensuring `~/.gemini/settings.json` is wired.

### OpenCode

OpenCode uses two complementary pieces:

- **`shmem-opencode` plugin** — auto-captures every conversation turn (user messages and assistant responses) just like Claude Code's hooks. No agent action required; capture is automatic.
- **`shmem-mcp` MCP server** — exposes `ask_memory` / `recall_memory` / `add_memory` as tools the agent can call explicitly to retrieve context.

Both are wired by the same init command.

**Step 1 — Global setup (once per machine):**

```bash
shmem init --for opencode --global
```

Equivalent to `shmem install --for opencode`. Writes the MCP server entry and `"shmem-opencode"` into `~/.config/opencode/opencode.json`. OpenCode auto-installs the plugin from npm on next startup.

**Step 2 — Per-project setup (once per repo):**

```bash
cd /your/project
shmem init --for opencode
```

This writes `./opencode.json` (project-scoped MCP config) and creates a `.shmem/project` marker. Without this step, all facts from that project route to `default` instead of a named project. Run it in every repo where you want per-project routing.

After wiring, import existing OpenCode history:

```bash
shmem import --from opencode
```

Each OpenCode session's working directory is used to derive the project name (via its git root), so imported facts automatically route to the right project. Use `--project` to override all sessions to a single target.

### Cursor

No automated wiring yet. Tell the user: *"Cursor doesn't have a public hooks API I can configure automatically. To wire shmem in, open Cursor Settings → MCP and add a new server with this command: `shmem-mcp`. After that, Cursor's agent will be able to call `ask_memory` / `recall_memory` / `add_memory`."*

### nanoclaw / OpenClaw / other self-hosted agent harnesses

These are container-based. Add `shmem-mcp` to the agent group's MCP config — specifics depend on the harness, so ask the user to point you at their fork's structure.

There are two topologies. **Prefer the second.**

**A. shmem inside the container.** Install the matching Linux release in the container image (do *not* mount a macOS host binary in — it will fail with `exec format error`), and mount `~/.shmem/db/` read-write so the agent can read and write.

**B. shmem on the host, reached over HTTP.** Run one `shmem-mcp --transport streamable-http` on the host and point every container at it. No binary in the image, no mount, no architecture matching, and one long-running server amortizes the per-process index build instead of paying it every invocation.

If you take B, three things bite in practice:

- **Use `host.docker.internal:8705`, not the Docker bridge IP.** Harnesses increasingly reject plain-HTTP MCP URLs except for `localhost` and `host.docker.internal`, and a stored `http://172.17.0.1:8705/mcp` gets dropped at container spawn — usually with the MCP server silently removed rather than an error the user sees.
- **Add it to `NO_PROXY`.** Any proxy that injects an `Authorization` header on outbound requests will overwrite shmem's bearer token, producing a `401 invalid token` that looks exactly like a bad key.
- **Both failures look identical to the agent** — "no memory tools" or an empty result. Verify from inside the container before believing either:

```bash
curl -sS -X POST http://host.docker.internal:8705/mcp \
  -H "Authorization: Bearer <your token from keys.json>" \
  -H 'Content-Type: application/json' \
  -H 'Accept: application/json, text/event-stream' \
  -d '{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"probe","version":"1"}}}'
```

A `200` with an `initialize` result means the path is good. `401` means something is rewriting the header — retry with `--noproxy '*'` to confirm it's the proxy.

Keep the container's `shmem-mcp` and the host's `shmem` on the same release. A client and server split across the unified-DB migration disagree about where facts live, and neither currently warns you.

### Anything else

Run `shmem install --for unknown`. This prints a manual config snippet covering MCP server registration that you can adapt for any host that speaks MCP. If the host doesn't speak MCP, tell the user shmem doesn't auto-wire it yet and offer to file an integration request.

## Step 4: Pick a project tag for the user's current directory

By default, every fact gets tagged with a project name derived from the user's current working directory. Run:

```bash
shmem init
```

This walks up from the current directory looking for an existing `.shmem/project` marker; if none, creates one named after the directory (sanitized: lowercase, dashes for non-alphanumeric).

If the user said "use shmem for this project" while sitting in a specific repo, this is the step that scopes captures to that project. If they're operating across many directories, skip this step — they'll fall back to the `default` project tag, which is fine.

## Step 5: LLM provider defaults (do this automatically)

`shmem install --auto` configures the QA provider for you. The priority order it uses:

1. `$ANTHROPIC_API_KEY` set → `SHMEM_QA_PROVIDER=anthropic`, model `claude-haiku-4-5-20251001`
2. else `$OPENAI_API_KEY` → `SHMEM_QA_PROVIDER=openai`, model `gpt-5.6-terra`
3. else `$GEMINI_API_KEY` → `SHMEM_QA_PROVIDER=gemini`, model `gemini-2.5-flash`
4. else Ollama daemon reachable at `localhost:11434` → `SHMEM_QA_PROVIDER=ollama`, model `qwen2.5:1.5b`
5. else `shmem install --auto` prints a structured `PROVIDER_REQUIRED` block on **stdout** (see contract below) and exits 0. Capture (hooks) is still configured; only `ask_memory` is blocked until the user picks a provider.

In the magic-moment majority case where the user has any LLM key in their env, step 5 lands them straight on `ask_memory` working. When you hit the PROVIDER_REQUIRED block, **relay it verbatim to the user** — it contains three explicit onramps phrased for the user, not for you.

Do **not** prompt the user to enter an API key in chat unless they specifically ask. The right channel is their own provider dashboard.

### PROVIDER_REQUIRED contract (stable; safe to grep)

When no provider can be configured non-interactively, `shmem install --auto` writes the following block to **stdout** (not stderr — agents grep stdout):

```
=== shmem: PROVIDER_REQUIRED ===

  ... three numbered onramps (Ollama / Anthropic key / hosted) ...

=== END shmem: PROVIDER_REQUIRED ===
```

The `=== shmem: PROVIDER_REQUIRED ===` open and `=== END shmem: PROVIDER_REQUIRED ===` close delimiters are an explicit contract — they will not change without a coordinated docs+code update. Detection logic:

```bash
shmem install --auto | tee /tmp/shmem_install.out
if grep -q "=== shmem: PROVIDER_REQUIRED ===" /tmp/shmem_install.out; then
  # extract the block and relay to the user
  sed -n '/=== shmem: PROVIDER_REQUIRED ===/,/=== END shmem: PROVIDER_REQUIRED ===/p' /tmp/shmem_install.out
fi
```

The exit code is still 0 — capture path is functional without an LLM provider. Only synthesis is blocked.

## Step 6: Hydrate from the user's existing tool history

**This is the step that makes shmem feel magical instead of just useful.** Without it, shmem is a database that starts learning today. With it, shmem knows everything the user has done with their other AI tools — months or years of context, available the moment install completes.

### Detect what's importable

Probe these paths and commands. Each detected source becomes an offer to the user. Don't import anything yet.

| Source | Detection |
|---|---|
| Claude Code transcripts | `~/.claude/projects/` exists and is non-empty |
| Cursor IDE history (macOS) | `~/Library/Application Support/Cursor/User/` exists |
| Cursor IDE history (Linux) | `~/.config/Cursor/User/` exists |
| Codex CLI rollouts | `~/.codex/sessions/` exists, or `$CODEX_HOME/sessions/` |
| OpenCode history | `~/.local/share/opencode/opencode.db` exists, or `$XDG_DATA_HOME/opencode/opencode.db` |
| ChatGPT export | `~/Downloads/chat-data*.zip` or `~/Downloads/data-*-batch-*.zip` (the OpenAI emailed export — one-shot import, not realtime) |
| GitHub history | `gh auth status` exits 0 (the `gh` CLI is installed and authenticated) |

For each source detected, you can preview the size:

```bash
shmem import --from claude-code --dry-run
shmem import --from cursor --dry-run
shmem import --from codex-cli  --dry-run
shmem import --from opencode --dry-run
shmem import --from chatgpt --dry-run    # one-shot import from the export zip
shmem import --from github --dry-run     # may take a few seconds; uses gh API
```

Dry-run prints how many sessions / facts would be imported without writing.

### Ask the user, in one message, with the value framed

**Do not auto-import without asking.** Tool history is sensitive — past conversations may include private code, customer info, half-formed ideas the user wouldn't want to make queryable. The right pattern is one clear ask that lays out what was found and what the value is. Adapt the phrasing to your voice, but the structure should match this shape:

> I can pull your existing AI tool history into shmem so we can talk about your past work, not just future conversations. I found:
>
> - **47** Claude Code project transcripts (`~/.claude/projects/`)
> - **12** Cursor workspaces (`~/Library/Application Support/Cursor/`)
> - **156** GitHub PRs / issues you authored (via `gh`)
>
> Importing means I (and any other agent you wire up to shmem) can answer questions like *"what did we decide about the auth refactor in November?"* or *"what's a recurring issue I keep hitting on this project?"* using your actual history instead of guessing.
>
> Want me to import it all? It takes a minute or so — no network calls except the GitHub one, no LLM costs. You can also skip and do this later with `shmem import --from <source>`. Or pick a subset (just Claude Code, just GitHub, etc.).

### Run the imports the user consented to

Default to importing all detected sources. If the user said "just X" or "skip Y", honor that.

```bash
# All
shmem import --from claude-code
shmem import --from cursor
shmem import --from codex-cli
shmem import --from opencode
shmem import --from chatgpt        # only if the user has the export zip
shmem import --from github

# Or selectively, e.g. user said "only Claude Code"
shmem import --from claude-code
```

These are safe to run in parallel (separate processes, each writes to the DB with its own write lock — they'll serialize naturally). For better UX, run sequentially and stream a status line per source so the user sees progress. The Claude Code / Codex / Cursor imports are fast (parse-and-insert, no LLM calls). The GitHub import calls the GitHub API for issue/PR bodies and review comments — slower but bounded.

By default the Claude Code, Cursor, Codex, Cline, and OpenCode imports tag facts with a project derived from the source's structure (Claude Code project dir, Cursor workspace, Codex session path), leaving the user's current project (from Step 4) unchanged.

**`--from github` is the exception**: without `--per-repo` it writes *every* repo's facts into the user's current project, so run it from a directory whose project you actually want the history in — or pass `--per-repo` (one project per repo, named `owner-repo`) or `--project <name>`. `--from files` and `--from chatgpt` likewise default to the current project, since neither source carries a workspace hint.

After imports complete, `shmem ask` searches across everything by default.

### Tell the user what happened

After all imports finish, surface the fact count delta and let them see the breadth:

```bash
shmem admin status   # shows total facts, source breakdown, project counts
```

A reasonable message: *"Imported 4,217 facts across 47 Claude Code projects, 12 Cursor workspaces, and 156 GitHub items. shmem now has context on everything you've done in those tools. Let's try a query."*

### What if no sources were detected

The user has nothing to import — they're new to AI tools or run everything in a fresh environment. Tell them: *"I didn't find existing AI tool history to import. shmem will start learning from this conversation forward. If you have history elsewhere (a different machine, a backed-up dotfiles archive), copy the relevant directories over and run `shmem import --from <source>` later."* Then proceed to verify.

## Step 7: Verify with the magic moment

You've now done all the wiring AND (if the user consented) pulled in their existing history. This is the demonstration moment — the difference between "I installed something" and "I installed something that already knows me."

### If the user did the history import

Pick a query you can answer specifically *because* of imported facts. Strong shapes:

```bash
shmem ask "what's a project I've been spending the most time on lately?"
shmem ask "what was the last thing we worked on in <one of their repos>?"
shmem ask "what are recurring problems I've hit on <topic the user mentioned earlier in this conversation>?"
```

If `SHMEM_QA_PROVIDER` resolved to something real (not mock) in Step 5, `ask` returns a synthesized answer. If it's still mock, fall back to `shmem query "<topic>" -n 5` and let the raw facts speak for themselves.

Tell the user: *"I just answered that from your actual history — none of this came from our conversation today. Any future agent you wire up to shmem will have the same access."*

This is the moment. Land it.

### If the user skipped the history import

Fall back to the live-conversation demo:

```bash
shmem query "<topic the user just talked about with you>" -n 3
```

You should see facts from this very install conversation. Tell the user: *"shmem is capturing our conversation right now — you can already search what we just discussed. When you want, import your past history and the value goes up dramatically."* This sets the hook for them to come back to Step 6 later.

## Second-agent install: "I already use shmem"

When a user tells you *"I already use shmem at https://shmem.secondmoment.ai, please use it for this project"*, the flow is the abbreviated path:

1. **Probe**: `shmem status --json`. If `installed: true`, the binary is already there.
2. **Don't reinstall** the binary or re-create projects. Each agent owns its own hooks; the *data* is shared but the *wiring* is per-host.
3. **Wire your specific agent in**: `shmem install --auto` (or `--for <your-host>`). This is the only step that does anything new — adds your host to `configured_hosts` and writes hooks/MCP config in your host's config file. Existing hosts' wiring is left alone.
4. **Set the project tag**: `shmem init` in the user's current directory (if they said "for this project").
5. **Check for un-imported sources.** Run the same detection as Step 6 above. If sources exist that don't appear in `shmem admin status`'s project list — for example, the user has `~/.codex/sessions/` but no Codex facts in shmem — the first agent didn't import them. Offer the user the chance to fill the gap now, using the same one-shot consent phrasing.
6. **Verify**: same magic moment as a fresh install — `shmem ask` should now return facts from every previously-configured agent that the user has used here, plus any newly-imported sources.

The cross-agent magic moment: *"I can see your conversation with Claude Code from yesterday about the auth refactor — want me to continue from there?"* — that's the demonstration that shmem is doing something other tools can't.

If `shmem status --json` reports `installed: false`, fall through to the full first-install flow above.

## Troubleshooting

### `shmem: command not found` after install

The binary went somewhere not on `$PATH`. Check `~/.local/bin/shmem` and `/usr/local/bin/shmem`. If found, tell the user how to add the directory to their shell's `$PATH`. If neither exists, the install script failed silently — retry with `sh -x` instead of `sh` (verbose tracing): `curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh -x` and look at the output for the first non-zero exit.

### Hooks not firing (Cowork specifically)

Known issue: Cowork isolates `~/.claude/settings.json` per session so the hooks shmem writes don't get picked up. Fall back to telling the user to use `ask_memory` / `add_memory` explicitly via the MCP tools rather than expecting auto-capture. The transcript-watcher daemon (`shmem watch`) will fix this; not shipped yet.

### `~/.codex/config.toml` got reformatted

Codex's hook install round-trips `config.toml` through a TOML library which strips comments and may reorder sections. Values are preserved. If the user had hand-written comments in `config.toml` they care about, tell them they're gone — apologize, suggest they grep recent backups (their dotfiles repo if they have one).

### Captures show the wrong `caller_agent`

If `shmem` was installed by a different agent before you and that agent wrote `SHMEM_CALLER_AGENT=<other>` into `~/.shmem/.env`, your hooks inherit that until you re-run `shmem install --auto`, which bakes `--caller-agent <your-host>` directly into the hook command. Re-run the dispatcher, and remove the line from `~/.shmem/.env`: the label belongs to each tool, not the machine. (The old `claude-code` default there is ignored automatically.)

### Permissions error on `~/.shmem/db/`

If shmem is being run as a different user than the one who installed it (e.g. via sudo, or in a containerized harness with a non-default uid), it can't read/write the DB. Check `ls -la ~/.shmem/db/` for ownership. If the install was done correctly by the right user, this should never happen — surface the situation to the user and ask which user account should own the data.

### Anything else

Check `~/.shmem/.env` for the actual config that's loaded; check `shmem admin status` (text output, more verbose than `status --json`) for what shmem itself thinks its state is; check `shmem upgrade --check` to see if a newer release would fix it. If you genuinely can't recover, the install ran in a state we didn't predict — tell the user what you tried, what you saw, and the `shmem admin status` output, and stop. Don't pretend it worked.

## What this guide does NOT cover

- **Hosted shmem server** (shared team memory). Different flow — see [Get Started: Hosted](../get-started/#hosted). The user has to obtain a bearer token from a server admin first.
- **Removing shmem** (`rm -rf ~/.local/bin/shmem ~/.local/bin/shmem-mcp ~/.shmem/`). If the user changes their mind, point them at this; don't auto-uninstall.
- **Re-importing changed history**. `shmem import` is idempotent on session IDs — re-running on the same sources skips already-imported sessions — but it doesn't currently detect rewritten or deleted content. If the user materially edits a past Claude Code transcript and wants the change reflected, they'll need to delete the relevant facts first.

