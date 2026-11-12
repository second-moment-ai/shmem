# Reference

The `shmem` and `shmem-mcp` binaries expose the same memory system through two interfaces: a shell-callable CLI (for Claude Code, Gemini CLI, scripts) and an MCP server (for Claude Desktop, Cursor, hosted teams). This page covers both, then the environment variables and transports that configure them.

For which of these surfaces we promise not to break — and what happens when we have to — see [compatibility](../compatibility/).

---

## CLI

All commands below are invoked as `shmem <subcommand>` unless noted. Run any command with `-h` for inline help.

### shmem install

Set up shmem on this machine in one non-interactive step: create the memory store, wire every detected agent (Claude Code, Codex, Gemini CLI, OpenCode), import their past sessions (Claude Code, Codex, Cursor, Cline, OpenCode), and find an LLM to answer with. Never prompts; safe to re-run. The [install script](../get-started/#install) runs it for you.

```bash
shmem install
```

| Flag | What it does |
|------|--------------|
| `--for <host>` | Wire only this agent: `claude-code`, `codex-cli`, `gemini-cli`, or `opencode`. Cursor, Cowork, nanoclaw and OpenClaw need manual wiring; the error links to the steps. |
| `--provider <name>` | Skip LLM detection and use this provider (`anthropic`, `openai`, `gemini`, `openrouter`, `ollama`, `claude-cli`, `codex-cli`, `mock`). |
| `--no-import` | Skip importing past sessions. |

LLM detection order: an existing `SHMEM_QA_PROVIDER`; an API key in the environment (Anthropic, OpenAI, Gemini, OpenRouter); Claude Code's Bedrock or Vertex settings (`CLAUDE_CODE_USE_BEDROCK` / `CLAUDE_CODE_USE_VERTEX`); a signed-in Claude Code or Codex CLI, used headlessly (`claude-cli` / `codex-cli`); and only when none of those exists and no hosted remote is configured, a running Ollama with a model pulled, with a warning that local answers are slower and weaker. The choice is written to `~/.shmem/.env`. With none, install prints how to add one and exits 0 — capture works without an LLM.

Agent-CLI providers inherit the parent command's network restrictions. When `CODEX_SANDBOX_NETWORK_DISABLED=1`, install warns that they may not answer in that Codex command sandbox. Calls still run, because Codex also sets the marker for allowlisted sandboxes that do reach the network, and a failure that looks like a cut-off network gets this explanation. Run `shmem ask` from a regular terminal outside the session, or configure an API provider in an environment with network access; adding a key does not bypass the sandbox. Merely running inside an agent session does not imply that networking is disabled.

Agent config locations honor `CLAUDE_CONFIG_DIR` (Claude Code), `CODEX_HOME` (Codex), `GEMINI_CLI_HOME` (Gemini CLI), and `XDG_CONFIG_HOME` (OpenCode); the data root honors `SHMEM_ROOT`.

### shmem init

Make the current directory a project: writes `.shmem/project`, so memories captured anywhere under it are tagged with that project and `shmem ask --here` scopes to it. Not needed to get started — `shmem install` already captures every session.

```bash
cd your-project
shmem init              # project named after the directory
shmem init my-app       # or name it
```

It changes nothing else in the repo; hooks, the memory note and the MCP server are per-user, from `shmem install`, which `init` runs first on a machine where shmem isn't set up. Commit `.shmem/project` so teammates' sessions in the repo share the project.

### shmem login / shmem logout

Sign this machine in to your shmem account, so its memory syncs with the account and every other machine signed in to it.

```bash
shmem login                                       # the server this machine syncs with, else SHMEM_LOGIN_SERVER, else hosted
shmem login --remote https://shmem.example.com    # another server
shmem login --no-browser                          # print a link to open anywhere, then paste the code it shows
shmem login --remote https://shmem.example.com/mcp --token sk-...   # operator-issued token, no browser
shmem logout
```

| Flag | What it does |
|------|--------------|
| `--remote <url>` | Sign in to this server instead. A URL without `/mcp` resolves to the address the server publishes for itself. |
| `--no-browser` | Don't open a browser: print a link to open on any computer, then read the sign-in code its page shows. Automatic over SSH (`SSH_CONNECTION` set) and on Linux with no display. |
| `--port <n>` | Listen for the browser's return on this loopback port, so it can be forwarded (`ssh -L n:127.0.0.1:n`). |
| `--switch-account` | Sign in as a different account than this machine's, without asking. |
| `--switch-server` | Move this machine to a different server than the one it syncs with, without asking. |
| `--token <token>` | Use a token from the server's operator (its `keys.json`) instead of signing in. |
| `--verbose` | Show the sync statistics behind the result lines. |

`shmem login` opens your browser to sign in with the server's identity provider, and the browser hands the result back to shmem on a local loopback port. The machine is then signed in, saved as the default remote in `~/.shmem/remotes.json`: it presents short-lived access tokens and renews them with the provider's refresh token as it goes. The output is a few result lines: who you're signed in as, how many memories uploaded from this machine (on the first sign-in to an account), what arrived from your other machines, and where else to use the account. Any line about access (such as an invite-only notice with a request-access link) or about the Claude app connector comes from the server, so another server shows its own or none. While a session works, running `shmem login` again prints the account, server and last sync instead of signing in again.

**Which server.** With no `--remote`, login uses the server this machine already syncs with; on a machine that has never signed in, `SHMEM_LOGIN_SERVER` if set; otherwise hosted (`https://shmem.secondmoment.ai/mcp`). Signing in to a different server than the one this machine syncs with, or as a different account, asks first, since it moves syncing there and uploads this machine's memory to it; `--switch-server` and `--switch-account` answer yes.

**New machines get everything.** The first sync catches up on the last 30 days, so answers work within seconds, then downloads the rest of the account's history in the background; `shmem status` shows `older memories: downloading` until it's done.

**Without a browser on this machine** (SSH, headless), sign-in uses the server's callback page: open the printed link on any computer, sign in, and paste the code the page shows. The code works only on the machine that started the sign-in, once, within 10 minutes; the PKCE verifier never leaves the machine. Against a server without the callback page, paste the full `127.0.0.1` address the browser lands on instead, or pick a port with `--port` and forward it.

**In Claude Code**, a signed-in machine turns off a claude.ai shmem connector (any connector whose name contains `shmem`) by adding a permissions deny rule for its tools, such as `mcp__claude_ai_shmem__*`, to `~/.claude/settings.json`: local shmem already covers the same account. `shmem logout` removes the rule. See [The Claude app](../claude-app/#on-a-computer-with-shmem-installed).

The machine stays signed in until `shmem logout`, or until the provider ends the session: it expires, it is revoked, or the account is deactivated. Then shmem says `signed out of <server>` (in `shmem status`, after commands that would have synced, and once an hour to your agent through the prompt hook); memory keeps saving locally and syncs after the next `shmem login`. A server that refuses this machine's credentials is reported the same way.

Sign-in needs a server with OIDC configured (`SHMEM_OAUTH_ISSUER`), reached over https (plain http only on a loopback host); the identity provider's endpoints must be https too. For a server without it, `--token` uses a token from its `keys.json`.

`shmem logout` ends this machine's session at the identity provider (through the server, or by revoking the token, whichever the provider supports) and removes the remote. Memory already on the machine stays and keeps saving; it no longer syncs, and logout says how many recent memories hadn't uploaded yet (they upload if you sign in again). A token that wasn't issued by sign-in can't be revoked this way; the server's operator removes it from `keys.json`.

### `shmem remote add | list | remove | show | set-default | set-token`

Manage remote shmem servers configured in `~/.shmem/remotes.json` (file mode 0600). To connect a machine to a server, use `shmem login`; these commands are for inspecting remotes and for advanced setups with more than one. The first remote added becomes the default; the sync layer uses it unless an explicit `<remote>` argument overrides on `push` / `pull`.

```bash
shmem remote add origin https://shmem.example.com/mcp --token sk-...
shmem remote list           # marker * shows default
shmem remote show origin    # full details including token
shmem remote set-default staging
shmem remote remove origin  # promotes the next remote to default
echo "$KEY" | shmem remote set-token origin   # replace the token in place
```

`set-token` replaces a remote's token, keeping its URL and default status; it reads the token from stdin when no token argument is given, which keeps it out of the process list. Apps that mint a short-lived key per session use it to install each new key (see [Embedding shmem](../embedded/)). On a remote signed in with `shmem login`, it ends that session.

### `shmem push [remote]`

Manually push local writes to a remote. Default mode drains the pending-write queue (writes that haven't yet made it because the client was offline). With `--all`, uploads every local fact, idempotent by `dedup_key`:

```bash
shmem push                # drain queue to default
shmem push --stranded     # list own facts that never reached the queue, confirm, push (--yes skips the prompt)
shmem push --all          # full upload of facts written here (never replicas)
shmem push staging --all  # explicit remote
```

### `shmem pull [remote]`

Pulls remote writes into the local DB. Default mode is delta-since-cursor, then a sweep of the projects shared with you; `--all` walks the entire remote dataset from time 0 (use after restoring from a backup or bootstrapping a fresh machine). You rarely need it: CLI reads, a local `shmem-mcp`'s read tools and background ticker, and the prompt hook all run the same pull automatically (see [Sharing: when a machine syncs](/docs/sharing#when-a-machine-syncs)). If another sync is already running, `shmem pull` waits for it to finish.

```bash
shmem pull           # delta-since-cursor from default
shmem pull --all     # bootstrap a fresh machine
```

### `shmem config show`

One-shot diagnostic that prints every effective shmem setting with **provenance** (where each value came from). Useful when answers seem off and you need to see what shmem is actually using — provider, model, API key presence, caller identity, project route, DB path, remote sync state, cursor age, reachability. Pass `--json` for machine-readable output.

```bash
shmem config show          # human-readable, every dimension with source
shmem config show --json   # for monitoring / dashboards
```

Every value line shows the source — `~/.shmem/.env`, `shell env`, `auto-detect from API key`, `default`, or `cwd .shmem/project walk-up`. Provenance is the load-bearing piece: knowing the QA provider is "anthropic" isn't enough — knowing it came from auto-detect vs explicit .env is what lets you reason about config drift between machines.

### `shmem ignore defaults | install`

Inspect or regenerate the default `~/.shmem/.shmemignore`. `shmem init` writes one with credential-redaction rules on first run; these subcommands let you regenerate it or seed per-project ignores:

```bash
shmem ignore defaults                                              # print the default rules
shmem ignore defaults > ~/.shmem/projects/myproj/.shmemignore      # seed per-project rules
shmem ignore install --force                                       # restore the global ignore to factory defaults
```

See [Get Started — filtering secrets](../get-started/#filtering-secrets-shmemignore) for the file format.

See [Get Started](../get-started/) for the full walkthrough and the "[Agents that span multiple directories](../get-started/#agents-that-span-multiple-directories)" section for the `--global` flow.

#### Per-directory hook routing

`shmem hook user-message` / `response` / `tool-use` / `gemini-response` resolve the target project in this order on every invocation:

1. Walk up from the `cwd` field in the hook's JSON payload looking for a `.shmem/project` marker file.
2. If none is found, use `SHMEM_DEFAULT_PROJECT` (set in `~/.shmem/.env` or your shell).
3. Then `SHMEM_PROJECT` (deprecated for the `shmem` CLI; still honored for one release with a one-shot warning. Continues to be the canonical config mechanism for `shmem-mcp`).
4. Otherwise, fall back to the `default` project.

This means globally-installed hooks route correctly even across many directories in one session — create per-directory routing by running `shmem init` inside each project you want tracked separately.

#### Duplicate hook registrations

Claude Code merges hook configs from every settings level (`~/.claude/settings.json`, the project's `.claude/settings.json`, and `.claude/settings.local.json`) and runs **all** of them per event — so shmem hooks installed both globally and in a project would capture every fact twice. shmem dedupes this at runtime: only the **most specific** registration captures. When the registered commands differ, the less specific invocation detects the more specific one and exits; when they're identical, sibling invocations race for an atomic per-event claim marker (under `~/.shmem/hook-dedup/`) and only the first captures. Set `SHMEM_HOOK_DEDUP=off` to disable — e.g. if two registrations intentionally write to different databases via env wrappers.

### shmem ask

Ask a question and get a grounded answer from memory. Runs the full question-answering pipeline.

```bash
shmem ask "What auth approach did we choose?"
```

Needs an LLM (see `shmem install`). With none configured locally, `ask` answers through the default remote's QA when one is configured (honoring `--project` and `--meta`; `--mine`, `--shared` and `--private` need a local LLM), and otherwise fails with a note on how to add one.

```
[temporal | 8 facts | 0.6s]

On February 12, you chose JWT over sessions because the API
needed to be stateless.
```

#### Default scope

When you run `shmem ask` from inside a project directory — one with a `.shmem/project` marker reachable by walking up from `cwd` — retrieval is automatically scoped to that project. If the project has zero matches, `shmem ask` auto-broadens to all projects and prints `(no facts in project=<X> — broadened to all projects)` on stderr before answering. From a directory without a marker, ask searches every project.

This matches the way `git`, `npm`, and most other CLI tools behave: operate on the local thing unless told otherwise.

Override the auto-default with the flags below or with `SHMEM_DEFAULT_PROJECT=ALL` in your environment / `~/.shmem/.env`.

#### Flags

| Flag | Description | Default |
|------|-------------|---------|
| `-t, --tree` | Path to MemoryDB directory | Active project |
| `-n, --max-facts` | Max facts to retrieve | `50` |
| `--now` | Override current time for temporal reasoning (RFC3339 or `YYYY/MM/DD`) | — |
| `-p, --project NAME` | Restrict to a specific project tag (explicit; no auto-broaden) | — |
| `--here` | Same as the auto-default but explicit; disables auto-broaden when empty | `false` |
| `--global` | Search every project (opt out of the auto-default current-project scope) | `false` |
| `--mine` | Restrict to facts the calling user authored (uses `SHMEM_CALLER_USER`) | `false` |
| `--shared` / `--private` | Restrict to shared-only or private-only facts | mixed |
| `--meta KEY=VALUE` | Only consider facts whose metadata matches (see [Metadata filters](#metadata-filters)) | — |

Requires an LLM provider for answer synthesis. Set `SHMEM_PROVIDER` (covers both roles), or `SHMEM_QA_PROVIDER` for synthesis alone.

### shmem query

Search facts directly with multi-index keyword matching. Lower-level than `ask` — returns raw facts without LLM synthesis. Same auto-default and auto-broaden behavior as `shmem ask`.

```bash
shmem query auth jwt                              # auto-scopes to current project; broadens if empty
shmem query --global auth jwt                     # search every project explicitly
shmem query -s user -p my-project database
shmem query --since 7d "deployment"
shmem query --meta branch=dev --meta thread=t1 --meta thread=t2 "deployment"
shmem query --ids secret | shmem delete --stdin
```

| Flag | Description | Default |
|------|-------------|---------|
| `-s, --source` | Filter by source type (`user`, `llm`, `tool`) | All |
| `-n, --limit` | Max results | `20` |
| `-p, --project NAME` | Restrict to a specific project tag (explicit; no auto-broaden) | — |
| `--here` | Same as the auto-default but explicit; disables auto-broaden when empty | `false` |
| `--global` | Search every project (opt out of the auto-default current-project scope) | `false` |
| `--mine` | Restrict to facts the calling user authored | `false` |
| `--shared` / `--private` | Restrict to shared-only or private-only facts | mixed |
| `--since` | Only include facts after this time (RFC3339 or relative: `1h`, `30m`, `7d`, `2w`) | — |
| `--before` | Only include facts before this time | — |
| `--meta KEY=VALUE` | Only include facts whose metadata matches (see [Metadata filters](#metadata-filters)) | — |
| `--full` | Show full fact content | Truncated |
| `--ids` | Output only fact IDs, one per line | `false` |

### shmem add

Add a memory to the database. Usually invoked by hooks; call directly only when the user explicitly asks to remember something.

Each `shmem add` should store one atomic fact — a single self-contained statement carrying its own names and keywords. Retrieval is keyword-based, so a paragraph that packs several facts together buries its entities where search can't rank them. To store many facts at once, use `--batch` with one fact per NDJSON line rather than concatenating them into one blob.

```bash
shmem add "The deploy key is in 1Password under 'prod-deploy'"
echo "User prefers dark mode" | shmem add -s user
shmem add -s llm "Suggested using connection pooling for the DB layer"
```

| Flag | Description | Default |
|------|-------------|---------|
| `-t, --tree` | Path to MemoryDB directory | Active project |
| `-s, --source` | Source type (`user`, `llm`, `tool`) | `user` |

Caller identity is stamped from `SHMEM_CALLER_USER` and an agent label: `SHMEM_CALLER_AGENT` if set, otherwise the agent running the command (`claude-code` under Claude Code, `codex-cli` under Codex), otherwise `cli`.

### shmem whoami

Show the two identities shmem tracks and whether they agree.

```bash
shmem whoami
```

```
author stamp:  alice@laptop
author agent:  claude-code
account:       alice

facts owned by "alice": 12043
facts owned by another identity: 6001  (not shareable)
```

Exits non-zero when the two disagree, so scripts can gate on it. See
[Author stamp vs. account identity](#author-stamp-vs-account-identity).

### shmem delete

Delete facts by ID. Accepts IDs as arguments or from stdin.

A fact in a shared space is first retracted from every space you can write to, so its readers drop their copies on their next sync. A fact still held by a space you can only read is kept, and the space's owner has to remove it. Retraction removes the fact itself, not what readers already learned from it.

```bash
shmem delete abc123 def456
shmem query --ids secret | shmem delete --stdin
shmem delete --project my-app abc123
```

| Flag | Description | Default |
|------|-------------|---------|
| `-p, --project` | Project name | Current project |
| `--stdin` | Read fact IDs from stdin (one per line) | `false` |

### shmem import

Import conversation history or local files into shmem. Seven sources today:

| `--from` | What it imports |
|----------|-----------------|
| `claude-code` | JSONL transcripts from `~/.claude/projects/` |
| `cursor` | Cursor IDE chat history from `~/Library/Application Support/Cursor/User/` |
| `codex-cli` | OpenAI Codex CLI rollouts from `~/.codex/sessions/` (or `$CODEX_HOME`) |
| `cline` | Cline VS Code extension + Cline CLI conversation history |
| `chatgpt` | One-shot import from a ChatGPT export `.zip` (auto-detected under `~/Downloads/`) |
| `github` | The auth'd user's PRs, issues, and review comments via the `gh` CLI |
| `files` | One fact per paragraph from `.md` / `.txt` (or anything via `--include`) files and directories. Pipe-friendly — accepts paths via positional args or stdin. |
| `agentgateway` | LLM conversations from an [agentgateway](https://agentgateway.dev) request-log database (`--db`) |

Common flags:

| Flag | Description | Default | Applies to |
|------|-------------|---------|------------|
| `-p, --project` | Target shmem project (creates if missing) | Current project (via `.shmem/project` walk-up), then `default` | all |
| `--dry-run` | Show what would be imported without writing | — | all |
| `--since YYYY-MM-DD` | Only import items after this date | — | `claude-code`, `cursor`, `codex-cli`, `cline`, `chatgpt`, `github`, `agentgateway` |

#### `--from agentgateway`

Backfills conversations an [agentgateway](https://agentgateway.dev) proxy has
already recorded, so a team that runs one has memory on day zero instead of
after a month of capture.

```bash
shmem import --from agentgateway --db ./agw-logs.db --dry-run     # preview
shmem import --from agentgateway --db ./agw-logs.db --since 2026-08-10
shmem import --from agentgateway --db ./agw-logs.db --include-system
```

| Flag | Description |
|------|-------------|
| `--db` | Path to the agentgateway request-log SQLite file (required) |
| `--limit` | Stop after this many rows (0 = all) |
| `--include-system` | Also import system-role prompts, which repeat on every call |

Requires the gateway to be persisting requests, with content capture on:

```yaml
config:
  database:      { url: /var/lib/agentgateway/logs.db }
  logging:
    database:    { url: /var/lib/agentgateway/logs.db }
frontendPolicies:
  accessLog:
    database:
      llm: full          # without this, rows carry metadata but no conversation
```

Two limits worth knowing before you plan around this:

- **Conversations only.** agentgateway writes this table for LLM (`ai`
  backend) traffic. MCP tool calls never reach it, so historical tool
  activity is not recoverable — only `shmem gateway serve` sees those, live.
- **Postgres is not supported yet.** agentgateway treats a `postgres://` URL
  as Postgres and anything else as SQLite; shmem reads the SQLite form.

Identity comes from the gateway's `agentgateway_user` and `agentgateway_group`
columns, which are populated only when an auth policy (`apiKey`, `jwtAuth`,
`basicAuth`) is attached to the route carrying the traffic. A route with no
auth policy yields anonymous facts.

#### `--from claude-code`

```bash
shmem import --from claude-code                      # one shmem project per Claude project dir (default)
shmem import --from claude-code --project mywork     # all Claude history into one shmem project
shmem import --from claude-code --dry-run            # preview
shmem import --from claude-code --since 2026-01-01   # only sessions after this date
shmem import --from claude-code --claude-project "-Users-me-repos-myrepo"  # filter
```

| Flag | Description | Default |
|------|-------------|---------|
| `--claude-project` | Filter to a specific Claude project directory name | — |

Without `--project`, each Claude project directory becomes its own shmem project. With `--project`, all sessions land in one project. Parse-and-insert — no LLM calls, so it's fast.

#### `--from cursor`

```bash
shmem import --from cursor                      # one shmem project per Cursor workspace (default)
shmem import --from cursor --project mywork     # all Cursor history into one shmem project
shmem import --from cursor --since 2026-01-01   # only sessions after this date
shmem import --from cursor --dry-run            # preview
```

Reads Cursor's local chat database under `~/Library/Application Support/Cursor/User/`. Without `--project`, each workspace folder becomes its own shmem project (named from the workspace path). With `--project`, all sessions land in one project.

#### `--from codex-cli`

```bash
shmem import --from codex-cli                       # all rollouts, routed per-cwd into shmem projects (default)
shmem import --from codex-cli --project mywork      # all rollouts into one shmem project
shmem import --from codex-cli --since 2026-04-21    # only sessions after this date
shmem import --from codex-cli --dry-run             # preview
```

Walks `~/.codex/sessions/` (or `$CODEX_HOME/sessions/`) for rollout JSONL files. Without `--project`, each session is routed into a shmem project derived from the session's recorded `cwd`. With `--project`, all sessions land in one project.

#### `--from chatgpt`

```bash
shmem import --from chatgpt                                # auto-detect chat-data*.zip in ~/Downloads/
shmem import --from chatgpt ~/Downloads/chat-data.zip      # explicit path
shmem import --from chatgpt ~/Downloads/chat-data.zip --project mywork
shmem import --from chatgpt --since 2026-01-01
shmem import --from chatgpt --dry-run
```

One-shot import (not realtime) of a ChatGPT export archive. Get the archive at [chat.openai.com/settings → Data Controls → Export](https://chat.openai.com/settings) — OpenAI emails you a download link to a `.zip` containing `conversations.json`. The importer reads that file and emits one fact per user / assistant text turn on the main thread of each conversation (forks abandoned via the in-app edit button are skipped via `current_node` walk).

| What's imported | What's skipped (counted, not failed) |
|---|---|
| Text turns from `user` and `assistant` authors | `system` / `tool` author turns |
| `content_type=text` content | `multimodal_text` (images), code interpreter output, `tether_quote`, etc. |

Without `--project`, facts land in the current project (via the `.shmem/project` walk-up, then `default`); there's no per-conversation routing because ChatGPT exports carry no cwd / workspace hint. With `--project`, every fact gets that tag.

Auto-detection scans `~/Downloads/` for `chat-data*.zip` (older OpenAI naming) and `data-*-batch-*.zip` (current naming, mid-2026); ambiguous matches fail with a list so you can pick one explicitly.

#### `--from github`

```bash
shmem import --from github                      # everything you authored, into the current project
shmem import --from github --per-repo           # one shmem project per GitHub repo
shmem import --from github --org acme           # restrict to a single org
shmem import --from github --repo acme/api --repo acme/web    # restrict to specific repos (repeatable)
shmem import --from github --since 2026-01-01   # only items after this date
shmem import --from github --dry-run            # preview
```

| Flag | Description | Default |
|------|-------------|---------|
| `--per-repo` | Route each GitHub repo into its own shmem project, named `owner-repo` | `false` (everything into the current project) |
| `--org` | Restrict to all repos in a single organization | — |
| `--repo OWNER/REPO` | Restrict to specific repos (repeatable) | — |

Pulls your own GitHub writing via the [`gh` CLI](https://cli.github.com/) — you must have `gh` installed and authenticated (`gh auth login`). If `gh` is missing or logged out, the import prints a note and exits without importing anything.

**What it imports.** The search is scoped to `--author=@me`, so the corpus is the PRs and issues *you opened*, plus the bodies of your own comments and reviews on them. Two consequences worth knowing before you rely on it:

- **Review work on other people's PRs is not imported.** A PR someone else opened, where you left a detailed review, never enters the corpus — the search never surfaces it.
- **Only your side of a thread is kept.** Replies from other people are filtered out, so an issue you filed imports your question but not the maintainer's answer.

Facts carry no diffs, patch content, or commit messages — titles and prose only. Each is tagged `imported_from=github` with the repo, item number, and URL in metadata, and timestamped with the item's GitHub creation time. Re-running is safe: imports dedupe on content, so unchanged items are skipped.

Note that `--since` filters on when an item was *created*, not when you last touched it — a long-running issue opened before the cutoff is excluded even if you commented on it yesterday.

#### `--from files`

```bash
shmem import --from files ~/notes ~/docs                          # walk dirs into the current project
shmem import --from files --project notes ~/notes                 # into a named project
find ~/notes -name '*.md' | xargs shmem import --from files -p notes
find ~/notes -name '*.md' | shmem import --from files -p notes    # or via stdin (no positionals)
shmem import --from files --include .md,.org ~/notes              # custom extensions
```

| Flag | Description | Default |
|------|-------------|---------|
| `--include` | Comma-separated extensions for directory walks. Explicitly-named files are always ingested regardless. | `.md,.txt` |

One fact per paragraph (paragraphs separated by blank lines). Paragraphs shorter than 10 characters are skipped. Each fact carries `source_file=<path>` metadata. Timestamps come from each file's mtime so re-importing the same file dedupes correctly.

If no positional args are given, `shmem import --from files` reads newline-separated paths from stdin until EOF — designed for `find ... | xargs ...` and `find ... | shmem import ...` workflows.

### shmem gateway serve

Receives OTLP access logs from an agent gateway and stores them as memories,
capturing agent traffic centrally instead of installing a hook on every
machine.

```bash
shmem gateway serve                                   # listen on 127.0.0.1:4318
shmem gateway serve --addr 0.0.0.0:4318 --token "$T"  # accept remote exporters
shmem gateway serve --project acme-api                # force a project tag
```

| Flag | Description | Default |
|------|-------------|---------|
| `--addr` | Address to listen on | `127.0.0.1:4318` |
| `--path` | OTLP logs path | `/v1/logs` |
| `--token` | Required bearer token (else `$SHMEM_INGEST_TOKEN`); unauthenticated if unset | — |
| `-p, --project` | Force a project tag on every ingested fact | — |
| `--include-system` | Store system-role prompt messages too | off |
| `--verbose` | Log every stored fact | off |

`GET /healthz` returns running counts of records, facts, duplicates and
skips.

Point agentgateway at it — no OpenTelemetry Collector is needed, though one
still works if you already fan out to other backends:

```yaml
frontendPolicies:
  accessLog:
    otlp:
      host: shmem-ingest.internal:4318
      protocol: http
      path: /v1/logs
    add:
      shmem_identity:   'coalesce(apiKey.user, apiKey.user_id, apiKey.owner, apiKey.name, jwt.sub, jwt.email, basicAuth.username, "")'
      shmem_team:       'coalesce(apiKey.group, apiKey.team, jwt.groups[0], "")'
      shmem_project:    'coalesce(request.headers["x-shmem-project"], apiKey.project, jwt.project, "")'
      shmem_client:     'coalesce(request.headers["x-title"], request.headers["user-agent"], "")'
      shmem_tool:       'mcp.tool.name'
      shmem_tool_args:  'mcp.tool.arguments'
      shmem_tool_res:   'mcp.tool.result'
      shmem_prompt:     'llm.prompt'       # content tier — opt in per route
      shmem_completion: 'llm.completion'
```

The identity expression coalesces deliberately rather than reading
`apiKey.user` alone. Deployments differ in where they put identity, and
agentgateway's own default chain misses some of them — Solo's reference
Helm chart, for instance, issues one key per team carrying
`metadata.user_id`, which is not in that chain. `coalesce` and `default` are
built-in CEL functions, so unset fields fall through instead of erroring.

On Kubernetes the same fields go in an `AgentgatewayPolicy`, which takes a
list rather than a map:

```yaml
spec:
  frontend:
    accessLog:
      attributes:
        add:
          - name: shmem_identity
            expression: coalesce(apiKey.user, jwt.sub, jwt.email, "")
```

##### Tagging traffic with a project

A gateway knows who is calling, never which codebase — so the project tag
has to come from the client, which does know. Every major agent runtime can
attach a custom header when pointed at a gateway, and
`request.headers["x-shmem-project"]` above picks it up.

Claude Code reads `ANTHROPIC_CUSTOM_HEADERS`, and honors it from a project
settings file — so the tag lives in the repo it describes, restoring the
directory-to-project mapping that hooks get from `cwd`:

```json
// .claude/settings.json, committed alongside the code
{
  "env": {
    "ANTHROPIC_BASE_URL": "https://llm-gateway.example.com",
    "ANTHROPIC_CUSTOM_HEADERS": "X-Shmem-Project: acme-api"
  }
}
```

opencode takes the same idea in its provider config:

```jsonc
{
  "provider": {
    "gateway": {
      "options": { "baseURL": "https://llm-gateway.example.com/v1" },
      "headers": { "X-Shmem-Project": "acme-api" }
    }
  }
}
```

Clients routed through OpenRouter already send `HTTP-Referer` and `X-Title`
app-attribution headers; `shmem_client` above captures the latter, which
identifies the tool (`opencode`, `Continue`) rather than the project. Note
that agentgateway reaches OpenRouter as an OpenAI-compatible backend, so
`llm.provider` reports `openAI` — read `gw.endpoint` to tell them apart.

Facts arrive untagged when no header is set, which is the intended
behaviour: an untagged fact is honest, a guessed one is misfiled.

Notes:

- **Identity is the gateway's.** `shmem_identity` becomes the fact's caller
  and owner, `shmem_team` its group, and every other attribute is kept under
  a `gw.*` metadata key. Attach the auth policy to *every* route you want
  attributed — including the LLM route, which is easy to miss and is the one
  carrying the conversations.
- **Projects are asserted, never inferred.** A gateway knows who is calling
  and where in the network, never which codebase. If a fact should carry a
  project, put it in API-key or JWT metadata and map it to `shmem_project`;
  otherwise facts are stored untagged.
- **Re-sent turns collapse.** Every agent call re-sends the whole
  conversation, so messages are keyed on content and stored once, dated when
  first seen.
- **shmem ignores its own MCP tools**, so memory reads and writes made
  through the same gateway are not re-recorded as facts.
- Content only arrives if your CEL bundle exports it. The default tier
  captures models, tokens and tool names but no conversation text.

### shmem admin

Administrative commands.

**Hosted vs local routing.** When a default remote is configured in `~/.shmem/remotes.json`, every `shmem admin group …` and `shmem admin project …` command transparently routes to the server's authoritative state via the matching MCP tool (`create_group`, `share_project`, etc.) — the local `~/.shmem/groups.json` and `~/.shmem/projects/` are not touched. Without a configured remote, the same commands run against local files as before. This is the only correct behavior for a multi-machine team: pre-routing, `shmem admin group create` on a hosted client silently updated only the local file, and the server never saw the group.

#### shmem admin status

```
Project: my-project
Path:    /Users/you/.shmem/projects/my-project
Facts:   247
Sources: llm=98, user=142, tool=7
Last:    2026-02-28 14:30 (5h ago)
Used:    asked or searched in 3 of the last 4 weeks
QA LLM:  anthropic/claude-haiku-5-5 (OK — provider serves this model)
Config:  /Users/you/.shmem/.env

Setup: OK — capturing from Claude Code, Codex
```

The QA line verifies the configured model against the provider's live
catalog — not just that an API key is present. Presence in the catalog
alone isn't enough either: OpenAI keeps retired models in `/v1/models`
with a past `shutdown_date` even though invoking them 404s, so the check
requires the model to be listed *and* not past its retirement date. A
model the provider has retired breaks reads while leaving writes working,
so the summary line reflects it:

```
QA LLM:  openai/gpt-5.3-chat-latest (MODEL NOT AVAILABLE — openai does not serve "gpt-5.3-chat-latest"; reads will fail)

openai rejected model "gpt-5.3-chat-latest": no such model — it does not exist, has been retired, or this API key has no access to it
  fix: SHMEM_QA_MODEL is set to a model openai does not serve — edit SHMEM_QA_MODEL in ~/.shmem/.env, or unset it to use shmem's default (gpt-5.6-terra)
  openai currently serves: gpt-5.6-luna, gpt-5.6-sol, gpt-5.6-terra
  see the full live list: `shmem admin models openai`

Setup: DEGRADED — writes work, reads will fail (QA model unavailable)
```

A model that still works but has a published retirement date is
reported without failing the setup, so there's time to act on it:

```
QA LLM:  openai/gpt-4.1-nano (OK for now — openai retires this model on 2026-10-23 (59 days); pick a replacement before then)

Setup: OK — capturing from Claude Code (hooks and MCP server)
```

| Flag | Description |
|------|-------------|
| `--no-probe` | Skip the live model verification (no network calls) |
| `--json` | Machine-readable probe; adds `qa_model` and `qa_model_status` (`ok` / `expiring` / `dead` / `unverified` / `skipped`) |

#### shmem admin models

Lists the models a provider serves right now, marking the one shmem is
configured to use. Run this when a model string needs replacing — the
provider's own catalog is the authority, so there's nothing to guess at.

```
$ shmem admin models openai
openai lists 124 models:
  gpt-5.6-sol
  gpt-5.6-terra  <- shmem is configured to use this
  gpt-5.6-luna
  gpt-4.1-nano  <- retires 2026-10-23
  gpt-5.3-chat-latest  <- RETIRED 2026-08-10 — not invokable
  ...
```

Retirement state is part of the listing, not a footnote: OpenAI keeps
retired models in its catalog, so an unannotated list would show a dead
model as if it were a valid choice. When the configured model is retired
or scheduled for retirement, that's called out explicitly at the end.

With no argument it uses the configured QA provider. `--json` emits the
list (with `shutdown_date` and `retired` per entry) for scripting.
Bedrock is not listable here — its catalog needs separate AWS
permissions.

#### shmem admin project

| Subcommand | Description |
|------------|-------------|
| `list` | List all projects with fact counts |
| `create <name>` | Create a new project (optional `-d` description) |
| `info <name>` | Show project path, fact count, and sharing info |
| `delete <name>` | Delete a project and its facts; each fact is deleted as `shmem delete` would, so shared facts are retracted first (requires confirmation or `-y`) |
| `share <project>` | Share a project with a group (`-g group -p r\|rw`) |
| `unshare <project>` | Remove group access from a project; its readers drop their copies on their next sync |
| `shared` | List projects shared with you via your groups |

#### shmem admin group

Manage groups for project sharing. Groups use `owner/name` namespacing (e.g. `alice/team-a`). Requires `SHMEM_CALLER_USER` to be set.

| Subcommand | Description |
|------------|-------------|
| `create <name>` | Create a new group (created as `<your-user>/name`) |
| `delete <owner/name>` | Delete a group you own |
| `invite <owner/name> <user>` | Invite a user |
| `accept <owner/name>` | Accept a pending invitation |
| `list` | List groups you own, belong to, and pending invitations |
| `members <owner/name>` | Show members of a group |

#### shmem admin migrate-owner-identity

Repoint `owner_user` at your account identity on facts written before that
account was known. Rewrites `owner_user` only — authorship (`caller_user`,
including its device suffix) is left untouched.

Only **locally-authored** facts are eligible. Facts replicated into your store
from other accounts (swept or pulled from shared projects) keep their real
owner and are reported as skipped.

| Flag | Description | Default |
|------|-------------|---------|
| `--to NAME` | Account identity to set as owner | Discovered via `whoami` |
| `--from NAME` | Only rewrite facts with this owner | Every owner that isn't `--to` |
| `--execute` | Actually rewrite (otherwise dry-run) | `false` |

```bash
shmem admin migrate-owner-identity                      # dry-run, target from the server
shmem admin migrate-owner-identity --to alice --execute
```

#### shmem admin telemetry

Turn anonymous usage reporting on or off. It is **off by default**. See [Telemetry](#telemetry) for what is sent once it is on.

| Subcommand | Description |
|------------|-------------|
| *(none)* | Show the current state of both usage reporting and the update check |
| `on` | Turn usage reporting on (writes `on` to `~/.shmem/telemetry`) |
| `off` | Turn it off, and silence the daily update check with it |

You can also set `SHMEM_TELEMETRY=on` or `SHMEM_TELEMETRY=off` in your environment.

### shmem docs

Open the shmem documentation in your browser. Serves the embedded docs site on localhost.

```bash
shmem docs
```

### Global flags

Available on all commands:

| Flag | Description | Default |
|------|-------------|---------|
| `--model` | LLM model name | Provider-specific |
| `--ollama-url` | Ollama server URL | `http://localhost:11434` |
| `-v, --verbose` | Enable verbose output | `false` |
| `--version` | Print version | — |

---

## MCP server

`shmem-mcp` exposes the same memory system to MCP clients. Sixteen tools split into core operations, project management, and multi-user group/sharing primitives.

### recall_memory

Use when you need raw facts from past conversations — e.g. scanning recent entries, finding specific decisions, or building context for a task. Returns timestamped facts ranked by relevance.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `query` | string | yes | Natural language search query |
| `max_facts` | int | no | Maximum facts to return |
| `token_budget` | int | no | Maximum tokens to return; uses greedy packing (default: 8000) |
| `max_fact_tokens` | int | no | Maximum tokens per fact before truncation (default: 500) |
| `since` | string | no | Only include facts after this time (RFC3339 or relative: `1h`, `30m`, `7d`, `2w`) |
| `before` | string | no | Only include facts before this time (RFC3339 or relative) |
| `caller_user` | string | no | Filter by user (e.g. "alice@macbook") |
| `caller_agent` | string | no | Filter by agent (e.g. "claude-code") |
| `project` | string | no | Project name or cross-user reference like "alice/my-app". When omitted, uses the effective-project default (see below). |
| `metadata` | object | no | Only include facts whose metadata matches, e.g. `{"branch": "dev", "thread": ["t1", "t2"]}` (see [Metadata filters](#metadata-filters)) |

**Effective project defaulting** (matches `shmem ask` / `shmem query`): when `project` is omitted, `shmem-mcp` resolves the effective project in this order — `.shmem/project` marker walking up from the server's cwd → `SHMEM_DEFAULT_PROJECT` env → none. If retrieval scoped to the resolved project returns zero facts, it auto-broadens to all projects and prepends `(no facts in project=<X> — broadened to all projects)` to the response so the calling agent can surface that to its user. Set `SHMEM_DEFAULT_PROJECT=ALL` in the server's env to disable the auto-default entirely. Any project scope, explicit or resolved, also includes your account-wide memory: your own memories with no project, such as what the Claude app saves (see [Projects](../projects/)). Reading another user's project never includes theirs.

Uses multi-index retrieval (keyword BM25 + temporal recency, plus an opt-in dense-embedding index).

### ask_memory

Use when the user asks about past work, decisions, or conversations. Retrieves relevant facts and generates a grounded answer. Preferred over `recall_memory` for most questions.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `question` | string | yes | Natural language question |
| `now` | string | no | Override current time for temporal reasoning (RFC3339 or `YYYY/MM/DD`) |
| `caller_user` | string | no | Filter context by user |
| `caller_agent` | string | no | Filter context by agent |
| `project` | string | no | Project name or cross-user reference. When omitted, uses the effective-project default — same shape as `recall_memory`. |
| `metadata` | object | no | Only draw the answer from facts whose metadata matches — same shape as `recall_memory`. |

The pipeline classifies the question type, extracts time filters, retrieves via multi-index search, formats context with timestamps and session grouping, runs a type-specific prompt, and returns a clean answer.

With no LLM configured on a local server, `ask_memory` answers through the default remote's QA when one is configured, and otherwise returns an error with setup instructions — never unsynthesized facts.

### Metadata filters

Facts can carry metadata: string key/value pairs set when they are written (the `metadata` field of `add_memory` and `add_memory_batch`), such as a branch or thread id. `recall_memory`, `ask_memory`, `shmem query` and `shmem ask` can restrict a read to facts whose metadata matches:

- Each key's value is one string, or a list of strings of which any may match. On the command line, repeat `--meta` with the same key for "any of".
- Different keys must all match. A fact that lacks a key does not match it.
- Keys you leave out don't constrain anything, so `{"branch": "dev"}` reads every thread on that branch.

The filter is applied inside each index, before results are ranked and cut, so a narrow filter returns the best matching facts rather than whatever matching facts happened to make the overall top results. It is a filter the caller chooses, not an access control: a caller that omits it reads everything its permissions allow.

Auto-broaden also applies: a question that returns zero facts under the auto-default project triggers a second pipeline run against all projects, with the broaden note prepended to the answer.

On an authenticated server, an account that holds no memory at all gets, from `ask_memory` and `recall_memory`: "This shmem account has no memory yet. Memory comes from your coding agents: install shmem on your computer (`<install URL>`) and sign in with this same email." The install URL is `SHMEM_INSTALL_URL`, or `/install` on the server's public host (`SHMEM_SERVER_DOMAIN`).

### add_memory

Preserve information across sessions. Usually saved automatically by hooks; call directly only when the user explicitly asks to remember something.

Facts are atomic: store one self-contained statement per call, with the names and keywords it should be found by. Retrieval is keyword-based (BM25), so an entity buried mid-paragraph in a multi-fact blob becomes unfindable — the write succeeds, but reads quietly miss. Never concatenate several facts into one write; split them into separate calls, or use `add_memory_batch` with one fact per entry.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `content` | string | yes | One atomic fact — a single self-contained statement (max 1MB) |
| `source` | string | no | Origin: "user", "llm", or "tool" (default: "user") |
| `project` | string | no | Project name or cross-user reference |

Caller identity is stamped automatically from the auth token (HTTP) or environment variables (stdio). Content is filtered through `.shmemignore` rules before storage.

### delete_memory

Use when the user asks to forget something or correct stored information. Find fact IDs with `recall_memory` first.

For a local agent, a fact in a shared space is first retracted from every space you can write to, so its readers drop their copies on their next sync. A fact still held by a space you can only read is kept, and the space's owner has to remove it. Retraction removes the fact itself, not what readers already learned from it. On an authenticated hosted server, the server retracts the fact from every shared project of yours that holds it, and a grantee's delete retracts it from the one space their grant reaches.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `fact_ids` | string[] | yes | List of fact IDs to delete |
| `project` | string | no | Project name |

### get_stats

Fact count, index sizes, storage details, operation counts. No parameters.

### list_sources

Breakdown by source type (user, llm, tool). No parameters.

### list_projects

Available projects with fact counts, descriptions, and a marker for the current project. No parameters.

### current_project

The active project name and path for this session. No parameters.

### login

Signs this machine in to a shmem account: the agent's way to run `shmem login`. **Local (stdio) server only**; the hosted server doesn't list it, since a connector signs in through its own OAuth. Call it only when the user asks to sign in or agrees to it.

| Parameter | Type | Required | Description |
|-----------|------|----------|-------------|
| `server` | string | no | Another server's URL, like `shmem login --remote` |
| `code` | string | no | The sign-in code the user pasted back, when signing in without a browser on this machine (SSH) |
| `switch_account` | bool | no | Set only after the user said yes to switching accounts |
| `switch_server` | bool | no | Set only after the user said yes to moving this machine to another server |

The first call starts sign-in and returns at once with the link (and opens the browser where there is one): relay it to the user. Each later call waits up to 45 seconds and returns the result lines, or "still waiting, call again". Over SSH the first call says so; ask the user for the code the page shows and call again with `code`. A question the user must answer (switching account or server) comes back as text to ask, never as a default yes. With no arguments on a machine already signed in, it says who you're signed in as. The first upload and catch-up run in the background, so they finish even if the agent session ends.

### whoami

The account identity your token authenticates as on this server. No parameters.

This is the canonical identity that owns your facts and that every share is
authorized against. It is not necessarily the same string as your local
`SHMEM_CALLER_USER` author stamp — see
[Author stamp vs. account identity](#author-stamp-vs-account-identity).

### Group & sharing tools (multi-user HTTP only)

These tools are available on multi-user HTTP servers (authenticated via bearer tokens). They enable unix-style project sharing: create groups, invite collaborators, grant read or read-write access to projects. A local `shmem-mcp` relays the group and project-grant tools, `create_group` through `list_shared_projects`, to your remote, so they work from an agent's local server once you've run `shmem login`.

| Tool | Purpose |
|------|---------|
| `create_group` | Create a new group (you become the owner; created as `<your-user>/name`) |
| `delete_group` | Delete a group you own |
| `invite_to_group` | Invite a user to a group you own |
| `accept_invitation` | Accept a pending invitation |
| `list_groups` | List groups you own, belong to, and pending invitations |
| `members_of_group` | List members of a group you own or belong to; `names: true` returns JSON with display names |
| `people` | Display names of you and the people in your groups (JSON) |
| `share_project` | Grant a group `r` or `rw` access to one of your projects |
| `unshare_project` | Revoke group access from a project; its readers drop their copies on their next sync |
| `list_shared_projects` | List projects others have shared with you |
| `create_project` | Register a project tag in your data root (config dir for per-tag `.shmemignore`) |
| `delete_project` | Permanently delete every fact tagged with the project from your data (irreversible). A deleted fact that is also in another of your shared projects is retracted from it first |
| `rename_project` | Rename a project tag — UPDATEs every matching fact in your data |
| `project_info` | Show fact count and sharing info for one of your projects |
| `get_share_rules` | Read your share rules as text, with a version for editing |
| `set_share_rules` | Replace your share rules; refused if they changed since the version you read |
| `share_updates` | What your share scans produced since you last checked: auto-shares to announce and new nominations to offer. Each is returned once |
| `set_sharing` | Turn sharing on or off for your account, when the server's operator offers it (`SHMEM_SHARING=on` on the server). With it on, the agent sharing tools (`share_facts`, `scan_shares` and the rest) work on your account's sharing workspace on the server; with it off, `share_status`, `share_log`, `share_show`, `discard_nomination` and `unshare_facts` still do, so what was shared can be reviewed and pulled back. With `if_unset`, it sets nothing if the account already has a setting; the CLI uses this to carry over the setting from a machine where sharing was on |
| `set_telemetry` | Local server only. Record your answer to whether shmem may send anonymous usage statistics from this machine; your agent asks you once, after an `ask_memory` answer, and calls it only with your explicit answer. See [Telemetry](#telemetry) |

Read access allows `recall_memory`, `ask_memory`, `get_stats`, `list_sources`. Read-write additionally allows `add_memory` and `delete_memory`.

**Cross-user project references**: once a project is shared with you, access it by prefixing the owner's username:

```
recall_memory(query="auth decisions", project="alice/my-app")
```

The server resolves `alice/my-app` to Alice's project directory, checks your group membership and permissions, then executes against her project.

### Author stamp vs. account identity

shmem tracks two identities per fact, and they answer different questions.

| Field | Question | Where it comes from | Typical value |
|-------|----------|---------------------|---------------|
| `caller_user` | Who wrote this? | `SHMEM_CALLER_USER` on the writing machine | `alice@laptop` |
| `owner_user` | Whose is it? | the account your token authenticates as | `alice` |

The author stamp is commonly **device-qualified**, because knowing which
machine produced a fact is useful provenance. The account identity is the one
the server can verify, so it is what authorization — including every share —
is checked against.

On a single machine with no remote the two are the same: shmem applies a
"writer is owner" default. Once you add a hosted remote whose account name is
spelled differently, they diverge, and two things follow:

- **Shares still work.** The author is canonicalized to your account on push,
  and the original stamp is preserved in the shared copy under an
  `author_stamp` metadata key. Nothing is re-attributed — it names the same
  person by the identity the server knows. This applies **only to facts this
  machine authored**: a fact someone else wrote (a replica pulled from a shared
  project) is pushed with its author untouched, so re-sharing it can never
  restate its authorship as yours.
- **Local owner filters will disagree.** `--mine` matches on `owner_user`, so
  facts still owned by the device-qualified spelling won't match your account.
  Fix that with
  [`shmem admin migrate-owner-identity`](#shmem-admin-migrate-owner-identity),
  which rewrites `owner_user` and leaves authorship alone.

Run [`shmem whoami`](#shmem-whoami) to see both identities and whether they
agree. Note that the two cannot be reconciled automatically: an account
identity may itself contain `@` (an email address), so there is no safe rule
for splitting a device suffix off a name.

---

## Transports

`shmem-mcp --transport <mode>` selects one of three transports.

### stdio (default)

Spawned as a subprocess by the MCP client. No auth — process-level isolation. Used by Claude Code, Claude Desktop, Cursor when running locally.

```json
{
  "mcpServers": {
    "shmem": {
      "command": "shmem-mcp",
      "env": {
        "SHMEM_PROJECT": "my-project",
        "SHMEM_QA_PROVIDER": "anthropic",
        "SHMEM_CALLER_AGENT": "claude-code"
      }
    }
  }
}
```

API keys go in `~/.shmem/.env`, not in `.mcp.json` (which may be committed to
git). Caller identity belongs there too: `shmem init` writes
`SHMEM_CALLER_USER` to `~/.shmem/.env`, and values in a committed `.mcp.json`
`env` block take precedence over it — so hardcoding one would stamp a single
developer's identity on every collaborator's facts.

### sse / streamable-http

Long-lived HTTP. Used for shared team servers and remote/hosted deploys.

```bash
# HTTP with per-key bearer tokens
shmem-mcp --transport streamable-http --port 8705
#   reads keys.json from the root: ~/.shmem/keys.json, or $SHMEM_ROOT/keys.json
```

| Flag | Description | Default |
|------|-------------|---------|
| `--transport` | `stdio`, `sse`, or `streamable-http` | `stdio` |
| `--host` | Bind address (HTTP transports) | `127.0.0.1` |
| `--port` | Bind port (HTTP transports) | `8705` |

**keys.json** (one entry is enough for a single user):

```json
{
  "keys": {
    "sk-alice-abc123": { "user": "alice@macbook", "agent": "claude-code" },
    "sk-bob-def456":   { "user": "bob@workstation", "agent": "claude-code" }
  }
}
```

The server stamps facts with the authenticated caller — callers cannot impersonate each other.

The keys file is always `keys.json` in the root; `SHMEM_KEYS_FILE` is no longer read. A leftover `SHMEM_KEYS_FILE` naming any other file stops the server at startup, rather than leaving it to run without the keys it was pointed at.

If any auth is configured but none of it loads (for example, an unreadable `keys.json` and no other provider), the server refuses every request rather than run unauthenticated.

Behind a reverse proxy on the same host (TLS termination forwarding to `127.0.0.1:8705`), requests reach `shmem-mcp` on loopback carrying your public `Host` header. With auth configured that is accepted. A server running without auth refuses such requests (403, `invalid Host header`), as protection against DNS rebinding: put auth on it, or have the proxy send `Host: 127.0.0.1:8705` upstream.

**Per-user login (OIDC)**: set `SHMEM_OAUTH_ISSUER` and `shmem-mcp` also accepts OAuth access tokens from that OpenID Connect provider, so MCP clients that support OAuth (such as Claude Desktop connectors) can log each person in as themselves. The provider runs the login; `shmem-mcp` validates the token's signature, issuer, audience, and expiry, and takes the caller's verified email from the token or the provider's userinfo endpoint. SAML identity providers work through any OIDC broker in front of them.

```bash
SHMEM_OAUTH_ISSUER=https://auth.example.com \
SHMEM_SERVER_DOMAIN=shmem.example.com \
shmem-mcp --transport streamable-http --port 8705
```

- A caller's first login creates an account in `auth.db` under the server root: the account id is the email, and a new data root is made under `users/`. Roots never move and are never shared between accounts. If the email is already an account id in `keys.json`, the login is bound to that account and its root instead, so existing users keep their memory when they start signing in. A login that matches an account it can't adopt (ids differing only in case, or one already bound) is refused until the operator binds it. Only emails the provider marks verified (`email_verified`, in the token or from userinfo) are accepted. The binding is recorded in `auth.db`, so removing the key from `keys.json` afterwards doesn't end that person's sign-in access; offboard them at the provider.
- `SHMEM_SERVER_DOMAIN` is the server's public host. MCP clients are given `https://<host>/mcp`, and a token is accepted only if it was issued for that URL (its `aud`), so tokens the same provider issues for other applications are refused.
- `SHMEM_OAUTH_ALLOWED_DOMAINS` (e.g. `example.com,example.org`) limits sign-in to verified emails at those domains. Set it whenever the provider can vouch for people the server isn't meant for: one shared by several organizations, or one with open sign-up. Matching is exact, so list subdomains separately; wildcards aren't accepted, except `*` on its own, which allows any domain explicitly (the same as unset, for builds that require the variable). A value that names no domain stops the server at startup rather than lifting the limit, and the startup log shows the domains in force. It applies to OIDC sign-in only; `keys.json` accounts are unaffected.
- `keys.json` keeps working alongside OIDC, and is tried first.
- **Moving `keys.json` users to sign-in.** `shmem-mcp accounts` lists every account and how it will sign in. An account whose id is its owner's email is adopted at that person's first sign-in, keeping its root. Any other account needs binding first: `shmem-mcp accounts bind <email> <account>` makes the first sign-in with that email use the existing account and its memory, instead of creating a new, empty one. Run it as the server's user, with the same `SHMEM_ROOT`; it is safe while the server runs.
- The CLI's OAuth client needs no registration: unless the server says otherwise, its client ID is the URL of a client metadata document this server publishes at `/oauth/shmem-cli.json`, which the provider fetches. `shmem login` signs in through the browser with a loopback redirect, and stays signed in by refreshing. `/auth/cli` tells the CLI which client ID to use and where to log out; `POST /auth/logout` asks the identity provider to end the caller's session, where it can.
- Unauthenticated requests get a 401 whose `WWW-Authenticate` header points at the Protected Resource Metadata (RFC 9728), served without auth at `/.well-known/oauth-protected-resource` and its path-suffixed form (`.../oauth-protected-resource/mcp`). A reverse proxy in front of `shmem-mcp` must pass those, `/oauth/shmem-cli.json`, `/auth/cli` and `/auth/logout` through without adding auth of its own.
- A request whose token the server can't verify, because its account database or the identity provider's userinfo endpoint is unreachable, times out, or answers 5xx or 429, gets a 503 with `Retry-After` and no `WWW-Authenticate` challenge, so clients don't send the user to sign in again. The cause is in the server log (`auth: could not verify a token: ...`), not the response. Signatures are checked against the provider's signing keys, which the server caches; a token signed with a key it can't fetch, or any OIDC token when the provider was unreachable at startup, is still answered 401.
- Identity providers that depart from these standards are adapted by an `oidcauth.Provider` (accepted tokens, the CLI's client ID, ending sessions, and optionally refusing tokens by their claims, such as the organization signed in to), set by a build of `shmem-mcp` that wraps `servermain.Main`. The standard build follows the standards.

Client side (`.mcp.json`):

```json
{
  "mcpServers": {
    "shmem": {
      "type": "streamable-http",
      "url": "https://shmem.example.com/mcp",
      "headers": { "Authorization": "Bearer sk-alice-abc123" }
    }
  }
}
```

---

## Environment variables

Consumed by both `shmem` and `shmem-mcp`.

### Project and data

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_DEFAULT_PROJECT` | Which project reads default to when no `.shmem/project` marker is found in cwd's walk-up. Set in `~/.shmem/.env` or your shell. The reserved value **`ALL`** means "do not auto-scope at all" and overrides a marker. It is uppercase because project names are lowercase-only, so `ALL` can never collide with a real project — unlike `global`, which is a perfectly valid project name. Replaces the deprecated `SHMEM_PROJECT` for the `shmem` CLI. | — |
| `SHMEM_DEFAULT_SCOPE` | **Deprecated** — set `SHMEM_DEFAULT_PROJECT=ALL` instead, so one variable answers "which project do reads default to". Still honoured, with a one-shot warning; removed two minor releases after v0.3.7. | — |
| `SHMEM_PROJECT` | **Deprecated for the `shmem` CLI** — prints a one-shot warning when consulted. Use `SHMEM_DEFAULT_PROJECT` (or a `.shmem/project` marker) instead. **Still the canonical config mechanism for `shmem-mcp`** — set per server instance in `.mcp.json`. | — |
| `SHMEM_ROOT` | Root data directory | `~/.shmem` |
| `CLAUDE_CONFIG_DIR` | Claude Code's config directory (Claude Code's own variable). `shmem install` writes hooks and the memory note there and imports transcripts from its `projects/`. | `~/.claude` |
| `CODEX_HOME` | Codex's home directory (Codex's own variable). `shmem install` writes hooks there and imports its `sessions/`. | `~/.codex` |
| `GEMINI_CLI_HOME` | Parent of Gemini CLI's `.gemini` config directory (Gemini CLI's own variable). `shmem install` writes hooks to `$GEMINI_CLI_HOME/.gemini/settings.json`. | home directory |
| `SHMEM_DB_PATH` | Explicit DB path (advanced, overrides project system) | — |
| `SHMEM_TREE_PATH` | **Deprecated** — renamed to `SHMEM_DB_PATH`. Still honoured, with a one-shot warning; removed two minor releases after v0.3.7. The old name predates the removal of the MTree page-file engine in v0.2.28: there is no tree, and the value names a directory holding a SQLite database. | — |
| `SHMEM_EMBED_MODEL` | Enable the opt-in dense-embedding index by naming an embedding model (e.g. `potion-retrieval-32M` for POTION, `nomic-embed-text` for Ollama, `text-embedding-3-small` for OpenAI). Vectors are persisted and embedded incrementally. Off by default — keyword + temporal indexes are the zero-config default. | — |
| `SHMEM_EMBED_PROVIDER` | Provider for the embedding index: `potion` (in-process, no API key, model downloaded once on first use; recommended), `ollama`, or `openai`. Set this when your QA/LLM provider has no embeddings API (`anthropic`, `bedrock`, `gemini`, …) — without it the embedder falls back to `SHMEM_QA_PROVIDER` → `SHMEM_LLM_PROVIDER` and embeddings stay disabled on those providers. `shmem admin status` reports the embedding index state on its `Embeds:` line. | falls back to `SHMEM_QA_PROVIDER`, then `SHMEM_LLM_PROVIDER`, then `ollama` |

**Project resolution order** (used by all CLI commands and hooks):

1. `.shmem/project` marker file (walk-up from cwd; per-directory routing wins)
2. `SHMEM_DEFAULT_PROJECT`
3. `SHMEM_PROJECT` (deprecated for CLI; honored for one release with warning)
4. `default`

### LLM provider

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_PROVIDER` | Provider for **both** roles — QA synthesis and routing. The simplest way to configure shmem: one choice, both jobs. A role-specific variable below overrides it for that role. | auto-detect |
| `SHMEM_MODEL` | Model for **both** roles. Overridden per role by `SHMEM_QA_MODEL` / `SHMEM_LLM_MODEL`. | provider default |
| `SHMEM_LLM_PROVIDER` | Routing/summarization provider: `ollama`, `anthropic`, `bedrock`, `vertex`, `openai`, `gemini`, `openrouter`, `claude-cli`, `codex-cli`, or `mock` | `ollama` |
| `SHMEM_LLM_MODEL` | Routing model | `qwen2.5:1.5b` (ollama), `claude-haiku-5-5` (anthropic), `gpt-5.6-luna` (openai), `gemini-3.8-flash` (gemini) |
| `SHMEM_QA_PROVIDER` | Provider for `ask_memory` synthesis. `claude-cli` / `codex-cli` answer through a signed-in Claude Code (`claude -p`, Haiku unless `SHMEM_QA_MODEL` says otherwise) or Codex (`codex exec`) — no API key, but each answer uses the agent plan. If unset, falls back to `SHMEM_LLM_PROVIDER`, then auto-detects from available API keys (anthropic > openai > gemini > openrouter). With none, `ask` adopts what `shmem install` would pick (an agent CLI sign-in, then a configured remote's QA, then a running Ollama) or fails with setup instructions. `shmem install` writes this so the resolved value is visible at the `.env` layer rather than only at runtime. | auto-detect |
| `SHMEM_QA_MODEL` | Override model for `ask_memory` synthesis. For `bedrock`, use a **cross-region inference-profile ID** (e.g. `us.anthropic.claude-haiku-5-5`, or the `eu.`/`jp.`/`au.`/`global.` prefix) — current Anthropic models on Bedrock reject their bare foundation-model ID on invoke. Leave unset to default to the Haiku 5.5 profile for your region; if your AWS account has no access to Haiku 5.5, shmem says so once and uses the Haiku 4.5 profile instead. For `vertex`, unset means Gemini (`gemini-3.8-flash`); set it to `claude` for shmem's default Claude, Haiku 5.5, which falls back the same way to Haiku 4.5 when your project or location doesn't serve it. `shmem install` writes `claude` when it finds Claude Code set up for Vertex. Falls back to `SHMEM_LLM_MODEL`, then to the provider's QA default — which for `openai` is `gpt-5.6-terra`, a tier above the `gpt-5.6-luna` routing default (synthesis reasons over up to 150K tokens of context; classification runs short structured prompts). | provider QA default |
| `SHMEM_SCAN_PROVIDER` | Provider for share scans and distillation (the share-rules evaluation behind nominations, and on a server the background scans it runs for every account with sharing on). If unset, the QA provider. | QA provider |
| `SHMEM_SCAN_MODEL` | Model for share scans and distillation, e.g. a cheaper model for a server's background scans. If unset, the QA model; when `SHMEM_SCAN_PROVIDER` names a different provider than QA, that provider's default instead. | QA model |
| `SHMEM_OLLAMA_URL` | Ollama server URL | `http://localhost:11434` |
| `SHMEM_AWS_REGION` | AWS region for the `bedrock` provider. Falls back to the AWS chain (`AWS_REGION` / profile region) if unset. | — |
| `SHMEM_AWS_AUTH_REFRESH` | Command run once before each Bedrock client build to refresh AWS credentials (e.g. an `aws sso login` wrapper). Runs per invocation — keep it fast and non-interactive. | — |
| `SHMEM_VERTEX_PROJECT` | GCP project ID for the `vertex` provider (Gemini and Claude on Vertex AI). Falls back to `GOOGLE_CLOUD_PROJECT`. Required when the provider is `vertex`. | — |
| `SHMEM_VERTEX_LOCATION` | Vertex region, e.g. `us-central1` (Gemini) or `us-east5` (Claude); `global` is accepted for models that support it. Falls back to `GOOGLE_CLOUD_LOCATION`. | `us-central1` |
| `SHMEM_OPENAI_BASE_URL` | Base URL for OpenAI-compatible APIs (Together AI, Groq, Fireworks) | `https://api.openai.com/v1` |
| `SHMEM_QA_MAX_FACTS` | Positive integer override for the per-call retrieval cap inside `ask_memory`. Wins over class-aware routing and over the caller-supplied `--max-facts`. Invalid values are ignored (with a stderr warning) and the caller's value is used. | unset (use caller arg or routing verdict) |
| `SHMEM_QA_MAX_TOKENS` | Output-token limit for `ask_memory` answers. An answer that reaches it ends with an `[answer truncated …]` note. Lower it if a local OpenAI-compatible server rejects the request because prompt plus limit exceed its context; raise it for very long answers. Invalid values are ignored (with a stderr warning). | 8192 |
| `SHMEM_NO_MODEL_PROBE` | Set to any non-empty value to disable the live model-list lookup. shmem otherwise asks the provider what it serves in order to name replacements when a configured model is dead, and to verify the model in `shmem admin status` / `shmem config show`. Set this in offline or egress-restricted environments. | unset (probing on) |
| `SHMEM_VERBOSE` | Set to any non-empty value to surface the per-`ask_memory` routing decision (question type + chosen max_facts) on stderr. Useful for debugging "why didn't shmem cite anything for X?". | unset |
| `SHMEM_QUIET` | Set to any non-empty value to silence **all** `shmem: warning [...]` diagnostics on stderr. These warnings are how shmem reports provider fallbacks, deprecated variables, and retrieval surprises — so quieting them trades noise for the chance of missing a real problem. Scripts parsing `--json` do not need it; warnings go to stderr, never stdout. | unset |

### API keys (put in `~/.shmem/.env`, not `.mcp.json`)

| Variable | Description |
|----------|-------------|
| `ANTHROPIC_API_KEY` / `SHMEM_ANTHROPIC_KEY` | Anthropic key (second form avoids collisions with other tools) |
| `OPENAI_API_KEY` / `SHMEM_OPENAI_API_KEY` | OpenAI key |
| `GEMINI_API_KEY` / `SHMEM_GEMINI_API_KEY` | Google Gemini key |
| `OPENROUTER_API_KEY` / `SHMEM_OPENROUTER_API_KEY` | OpenRouter key |
| Amazon Bedrock (`bedrock`) | No shmem key — uses the standard AWS credential chain (env vars, shared profile, **SSO**, assumed role, IMDS). Run `aws sso login` and select the profile via `AWS_PROFILE`; or set `AWS_BEARER_TOKEN_BEDROCK`. Set the region with `SHMEM_AWS_REGION`/`AWS_REGION`. |
| Google Vertex AI (`vertex`) | No shmem key — uses Google Application Default Credentials (`GOOGLE_APPLICATION_CREDENTIALS` service-account key, `gcloud auth application-default login`, or GCE/GKE workload identity). Set `SHMEM_VERTEX_PROJECT` and `SHMEM_VERTEX_LOCATION`. The model name selects the family: `gemini-*` or `claude-*`. |

### Caller identity and HTTP auth

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_CALLER_USER` | Caller user identity (stamped on facts) | — |
| `SHMEM_CALLER_AGENT` | Caller agent label. Set it per tool (an MCP server's `env` block, a hook's `--caller-agent`), not in `~/.shmem/.env`. When unset, the CLI uses the agent running it or `cli`, and the MCP server uses the client's name from the MCP handshake. | detected |
| `SHMEM_API_KEY` | Deprecated: one shared bearer token for HTTP transports, every caller getting `SHMEM_CALLER_USER`'s identity. Use a one-entry `keys.json` | — |
| `SHMEM_OAUTH_ISSUER` | OIDC issuer URL; enables per-user OAuth login on HTTP transports | — |
| `SHMEM_SERVER_DOMAIN` | The server's public host (`shmem.example.com`, or `http://localhost:8705` for local testing); MCP is at `<host>/mcp`. Required with an issuer | — |
| `SHMEM_INSTALL_URL` | Where the server's empty-account answer tells people to install shmem | `https://<SHMEM_SERVER_DOMAIN>/install` |
| `SHMEM_AUTH_ACCESS_NOTE` | One line of plain text `shmem login` shows under the sign-in link and in place of an identity-provider error, such as how to get access to this server. Unset shows nothing | — |
| `SHMEM_LOGIN_SERVER` | Client side: the server `shmem login` signs in to on a machine that has never signed in, for installers that point a company's machines at its own server | hosted |
| `SHMEM_OAUTH_ALLOWED_DOMAINS` | Comma-separated email domains allowed to sign in over OIDC; unset or `*` allows any verified email the issuer vouches for | — |

### Incognito mode

Set `SHMEM_INCOGNITO=1` to suppress all hook writes for the duration of a session. Useful for benchmark runs, demos, or any time you want to use shmem tools without the conversation being captured.

```bash
SHMEM_INCOGNITO=1 shmem ask "what was the last thing we worked on?"
```

When set, `shmem hook` subcommands return immediately without writing. `shmem ask`, `shmem query`, and MCP reads are unaffected — reads always work. Only writes are suppressed.

### Telemetry

**shmem sends no usage data unless you turn it on.** It is off by default, and nothing below happens until you opt in.

shmem asks once. The first `shmem ask` you run in a terminal that answers ends with the question (default no), and your agent asks too: once per machine, after an `ask_memory` answer, it is told to put the question to you and record your explicit answer with the `set_telemetry` tool. Whichever answer comes first is kept, and a no is remembered, so you aren't asked again. Nothing asks during install.

```bash
shmem admin telemetry        # show what's on
shmem admin telemetry on     # opt in — persistent, writes ~/.shmem/telemetry
shmem admin telemetry off    # opt out, and silence the update check too
```

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_TELEMETRY` | `on` enables usage reporting; `off` disables it *and* the update check | unset — usage reporting off, update check on |
| `SHMEM_TELEMETRY_URL` | Collector URL. Point it at your own endpoint, or anywhere, to keep reports inside your network | `https://shmem.secondmoment.ai/v1/ping` |

The environment variable takes precedence over the persistent setting.

There are three states, not two, because the update check and the usage heartbeat disclose very different things:

| Setting | Usage reporting | Update check |
|---------|-----------------|--------------|
| unset (default) | off | on |
| `on` | on | on |
| `declined` (a no to the question) | off | on |
| `off` | off | off |

Leaving it unset sends nothing about you or your store. Setting it to `off` additionally stops the [update check](#update-check), on the reading that someone who says "off" means no network calls at all.

Reports go to `shmem.secondmoment.ai`, the same host shmem already syncs with. There is no third-party analytics vendor in the path, and no key baked into the binary — a build from source behaves exactly like the released one, which you can verify by reading [`internal/telemetry`](https://github.com/second-moment-ai/shmem/blob/main/internal/telemetry/telemetry.go).

Usage reporting is also suppressed when a CI environment is detected (`CI`, `GITHUB_ACTIONS`, `GITLAB_CI`, `BUILDKITE`, `CIRCLECI`, `TRAVIS`, `TEAMCITY_VERSION`, or `JENKINS_URL` set to anything other than `false` or `0`). Ephemeral runners would otherwise register as new installs, since the anonymous ID derives from the machine's hostname.

Once on, two kinds of event are sent:

**Heartbeat** (at most once per ~20h, from either `shmem` or `shmem-mcp` — whichever you run): a hashed anonymous machine ID, shmem version, OS/arch, fact count, rolling 7-day activity counts (recalls / asks / inserts, distinct callers), active weeks, the configured QA provider/model, and a hashed project name (for cardinality only). The last-sent timestamp lives at `~/.shmem/.last_heartbeat`.

**Activation milestones** (at most once each, ever): a hashed anonymous machine ID, shmem version, OS/arch, and which milestone was reached — `installed` (first run of any command), `configured` (`shmem install` finished), `imported` (an import first stored facts), and `first_read` (a successful `ask` or `query`). These record whether setup actually completed; the heartbeat alone cannot, because it only starts once `shmem-mcp` is running. Fired milestones are recorded in `~/.shmem/.activation`, which may be deleted safely.

**What is never sent**: fact content, queries, answers, project names in the clear, API keys, or any personal identity. Sends are best-effort with a 3-second timeout and never block a command.

### Update check

shmem checks at most once per ~20 hours whether a newer release exists, and prints a small notice on stderr when the running binary is behind. **The check sends no identifier of any kind** — no machine ID, no auth, no statistics — which is why it is on by default while the heartbeat above is not. It runs in a background goroutine after the command finishes, so it never adds latency.

By default it reads the public GitHub Releases API for the [tap repository](https://github.com/second-moment-ai/homebrew-tap/releases). If you have opted in to usage reporting, the heartbeat response carries the same answer, so an opted-in machine makes one network call a day rather than two.

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_NO_UPDATE_CHECK` | Set to any value to disable the update-check nag, leaving everything else alone | unset |

The check is also suppressed when:
- `SHMEM_TELEMETRY=off` is set, or `shmem admin telemetry off` was run (master kill switch)
- running under CI
- the binary is a development build (`shmem --version` shows `dev`)
- the command is `init`, `install`, `hook`, `docs`, `version`, `help`, or `upgrade`

The same switches apply to `shmem-mcp` running over HTTP: its `/v1/ping` endpoint answers heartbeats with the latest release, which it looks up on the GitHub Releases API at most once an hour. With `SHMEM_NO_UPDATE_CHECK` set or telemetry off, the server makes no such lookup and answers without a version.

When stderr is a terminal, a behind binary gets the full notice. When it is a pipe — which is every agent-mediated invocation — a single compact line is printed instead, at most once per 24 hours, so an agent driving shmem learns an upgrade exists without scripts drowning in repeats.

State (last-check timestamp + cached latest version) lives at `~/.shmem/.update-check.json` and may be deleted safely at any time. When you upgrade, the next invocation refreshes the cache automatically.
