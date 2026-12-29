# CLI

All commands below are invoked as `shmem <subcommand>` unless noted. Run any command with `-h` for inline help.

## shmem install

Set up shmem on this machine in one non-interactive step: create the memory store, wire every detected agent (Claude Code, Codex, GitHub Copilot CLI, Antigravity, OpenCode), import their past sessions (Claude Code, Codex, GitHub Copilot CLI, Cursor, Cline, OpenCode), and settle what answers questions. Safe to re-run. The [install script](../get-started/#install) runs it for you.

```bash
shmem install
```

| Flag | What it does |
|------|--------------|
| `--for <host>` | Wire only this agent: `claude-code`, `codex-cli`, `copilot-cli`, `antigravity`, or `opencode`. Cursor, Cowork, nanoclaw and OpenClaw need manual wiring; the error links to the steps. |
| `--login` | Also sign this machine in to your shmem account, as [`shmem login`](#shmem-login--shmem-logout) does, once past sessions are imported. `SHMEM_LOGIN=1` does the same through the install script: `curl … \| SHMEM_LOGIN=1 sh`. |
| `--provider <name>` | Answer with this LLM from now on, signed in or not (`anthropic`, `openai`, `gemini`, `openrouter`, `ollama`, `claude-cli`, `codex-cli`, `mock`), or, with `account`, let the server you're signed in to answer. `account` removes the provider and model set in `~/.shmem/.env`; API keys stay. |
| `--no-import` | Skip importing past sessions. |
| `--statusline` | Show this session's memory in Claude Code's status line, with [`shmem statusline`](#shmem-statusline). Off unless you pass it. |

What answers, in order: an existing `SHMEM_QA_PROVIDER`; the server this machine is signed in to, when it answers for its accounts, as the [hosted service](../hosted-setup/#who-answers-your-questions) does; an API key in the environment (Anthropic, OpenAI, Gemini, OpenRouter); Claude Code's Bedrock or Vertex settings (`CLAUDE_CODE_USE_BEDROCK` / `CLAUDE_CODE_USE_VERTEX`); a signed-in Claude Code or Codex CLI, used headlessly (`claude-cli` / `codex-cli`); and only when none of those exists and no hosted remote is configured, a running Ollama with a model pulled, with a warning that local answers are slower and weaker. The choice is written to `~/.shmem/.env`. An LLM install found, rather than one you named, gives way to a server that answers when you sign in to one. With none, install prints how to get answers and exits 0 — capture works without an LLM.

Agent-CLI providers inherit the parent command's network restrictions. When `CODEX_SANDBOX_NETWORK_DISABLED=1`, install warns that they may not answer in that Codex command sandbox. Calls still run, because Codex also sets the marker for allowlisted sandboxes that do reach the network, and a failure that looks like a cut-off network gets this explanation. Run `shmem ask` from a regular terminal outside the session, or configure an API provider in an environment with network access; adding a key does not bypass the sandbox. Merely running inside an agent session does not imply that networking is disabled.

Claude Code's status line is opt-in. `shmem install --statusline` sets it to [`shmem statusline`](#shmem-statusline) if no other status line is configured; if you have your own, it leaves yours alone and prints the setting to add instead. Later installs keep the status line shmem set, updating its path if the binary moved, and never add one you didn't ask for. [`shmem statusline off`](#shmem-statusline) removes it.

Agent config locations honor `CLAUDE_CONFIG_DIR` (Claude Code), `CODEX_HOME` (Codex), and `XDG_CONFIG_HOME` (OpenCode); the data root honors `SHMEM_ROOT`.

## shmem init

Make the current directory a project: writes `.shmem/project`, so memories captured anywhere under it are tagged with that project and `shmem ask --here` scopes to it. Not needed to get started — `shmem install` already captures every session.

```bash
cd your-project
shmem init              # project named after the directory
shmem init my-app       # or name it
```

It changes nothing else in the repo; hooks, the memory note and the MCP server are per-user, from `shmem install`, which `init` runs first on a machine where shmem isn't set up. Commit `.shmem/project` so teammates' sessions in the repo share the project.

## shmem login / shmem logout

Sign this machine in to your shmem account, so its memory syncs with the account and every other machine signed in to it.

```bash
shmem login                                       # the server this machine syncs with, else SHMEM_LOGIN_SERVER, else hosted
shmem login --remote https://shmem.example.com    # another server
shmem login --no-browser                          # print a link to open anywhere, then paste the code it shows
shmem login --remote https://shmem.example.com/mcp --token sk-...   # operator-issued token, no browser
shmem login --remote https://shmem.example.com/mcp --token - < token.txt   # same, token from stdin
shmem logout
```

| Flag | What it does |
|------|--------------|
| `--remote <url>` | Sign in to this server instead. A URL without `/mcp` resolves to the address the server publishes for itself. |
| `--no-browser` | Don't open a browser: print a link to open on any computer, then read the sign-in code its page shows. Automatic over SSH (`SSH_CONNECTION` set) and on Linux with no display. |
| `--switch-account` | Sign in as a different account than this machine's, without asking. |
| `--switch-server` | Move this machine to a different server than the one it syncs with, without asking. |
| `--follow-server` | Go where the server says your account lives, even on a different site, without asking. Only matters for a server whose operator runs an [account service](transports.md#account-service). |
| `--token <token>` | Use a token from the server's operator (its `keys.json`) instead of signing in. `--token -` reads it from stdin, which keeps it out of shell history and the process list. The server must be https (plain http only on a loopback host, or anywhere with `SHMEM_ALLOW_HTTP_REMOTE=1` on a network you trust). |
| `--verbose` | Show the sync statistics behind the result lines. |

`shmem login` opens your browser to sign in with the server's identity provider, and the browser hands the result back to shmem on a local loopback port. The machine is then signed in, saved as the default remote in `~/.shmem/remotes.json`: it presents short-lived access tokens and renews them with the provider's refresh token as it goes. The output is a few result lines: who you're signed in as, how many memories uploaded from this machine (on the first sign-in to an account), what arrived from your other machines, what answers your questions from here on, and where else to use the account. The hosted service answers them itself, with no API key of yours, unless you chose an LLM with `shmem install --provider`.

**Which projects sync.** The first time a machine syncs with an account, login lists the machine's projects with their memory counts and asks which sync: all of them, none, or the ones you pick. Memory saved outside a project is the `default` project, and past agent sessions `shmem install` imported count too. Enter means none.
- A project that syncs uploads its memory and keeps syncing.
- One that doesn't is local-only on this machine: its memory stays here, still searchable, and nothing in it uploads, now or later.
- Projects you start using after login sync.

`shmem admin project list` shows which is which, and `shmem admin project sync <name>` syncs a local-only project later. Writes still queued from a previous account or server aren't sent to the new account unless their project syncs. Signing back in to the account this machine synced as before signing out doesn't ask again. With no terminal to ask on (an agent or a script running login), none sync until someone chooses. Until then, `shmem status` and other commands say the choice is still to make, agents are reminded to ask, and running `shmem login` again on the signed-in machine asks it. `--sync all`, `--sync none`, or `--sync-project <name>` (repeatable) answers for scripts. Any line about access (such as an invite-only notice with a request-access link) or about the Claude app connector comes from the server, so another server shows its own or none. While a session works, running `shmem login` again prints the account, server and last sync instead of signing in again.

**Which server.** With no `--remote`, login uses the server this machine already syncs with; on a machine that has never signed in, `SHMEM_LOGIN_SERVER` if set; otherwise hosted (`https://shmem.secondmoment.ai/mcp`). Signing in to a different server than the one this machine syncs with, or as a different account, asks first, since it moves syncing there; `--switch-server` and `--switch-account` answer yes. That account's first sync then asks which projects sync, as above.

**Servers that send you on.** An operator who runs several servers can have each one name an [account service](transports.md#account-service), which says which server your account lives on. Login then signs you in once, asks the account service, and ends up signed in to that server, which is the one saved as this machine's remote. Within one site (`memory.example.com` to `eu.example.com`) that needs no answer from you. If the account service or your account's server is on a different site, login shows both names and asks first; `--follow-server` answers yes, and with no terminal to ask on login stops and changes nothing. If your account has moved off the server this machine syncs with, login asks as it does for any change of server (`--switch-server`). When the account service isn't answering, a machine that already syncs with the server stays signed in to it, with a note; a machine that has never signed in can't until the service is back.

**New machines get everything.** The first sync downloads the last 30 days, so answers work within seconds, then the rest of the account's history in the background; `shmem status` shows `older memories: downloading` until it's done.

**Without a browser on this machine** (SSH, headless), sign-in uses the server's callback page: open the printed link on any computer, sign in, and paste the code the page shows. The code works only on the machine that started the sign-in, once, within 10 minutes; the PKCE verifier never leaves the machine. A server without the callback page can't sign in a machine no browser can reach; sign in elsewhere, or use `--token`.

**In Claude Code**, a signed-in machine turns off a claude.ai shmem connector (any connector whose name contains `shmem`) by adding a permissions deny rule for its tools, such as `mcp__claude_ai_shmem__*`, to `~/.claude/settings.json`: local shmem already covers the same account. `shmem logout` removes the rule. See [The Claude app](../claude-app/#on-a-computer-with-shmem-installed).

The machine stays signed in until `shmem logout`, or until the provider ends the session: it expires, it is revoked, or the account is deactivated. Then shmem says `signed out of <server>` (in `shmem status`, after commands that would have synced, and once an hour to your agent through the prompt hook); memory keeps saving locally and syncs after the next `shmem login`. A server that refuses this machine's credentials is reported the same way.

Sign-in needs a server with OIDC configured (`SHMEM_OAUTH_ISSUER`), reached over https (plain http only on a loopback host); the identity provider's endpoints must be https too. For a server without it, `--token` uses a token from its `keys.json`.

`shmem logout` ends this machine's session at the identity provider (through the server, or by revoking the token, whichever the provider supports) and removes the remote. Memory already on the machine stays and keeps saving; it no longer syncs, and logout says how many recent memories hadn't uploaded yet (they upload if you sign in again as the same account). A token that wasn't issued by sign-in can't be revoked this way; the server's operator revokes it with `shmem-mcp keys revoke`.

## `shmem remote add | list | remove | show | set-default | set-token`

Manage remote shmem servers configured in `~/.shmem/remotes.json` (file mode 0600). To connect a machine to a server, use `shmem login`; these commands are for inspecting remotes and for advanced setups with more than one. The first remote added becomes the default; the sync layer uses it unless an explicit `<remote>` argument overrides on `push` / `pull`. Each remote receives its token, so its URL must be https; plain http is accepted only on a loopback host (`localhost`, `127.0.0.1`, `::1`).

```bash
shmem remote add origin https://shmem.example.com/mcp --token sk-...
shmem remote list           # marker * shows default
shmem remote show origin    # full details including token
shmem remote set-default staging
shmem remote remove origin  # promotes the next remote to default
echo "$KEY" | shmem remote set-token origin   # replace the token in place
```

`set-token` replaces a remote's token, keeping its URL and default status; it reads the token from stdin when no token argument is given, which keeps it out of the process list. Apps that mint a short-lived key per session use it to install each new key (see [Embedding shmem](../embedded/)). On a remote signed in with `shmem login`, it ends that session.

## `shmem push [remote]`

Manually push local writes to a remote. Default mode drains the pending-write queue (writes that haven't yet made it because the client was offline). With `--all`, uploads every local fact, idempotent by `dedup_key`. Projects that are local-only on this machine (`shmem admin project unsync`) are left out unless named with `--project`:

```bash
shmem push                # drain queue to default
shmem push --stranded     # list own facts that never reached the queue, confirm, push (--yes skips the prompt)
shmem push --all          # full upload of facts written here (never replicas)
shmem push --all --project work  # only one project's facts (repeatable); names a local-only project to push it anyway
shmem push staging --all  # explicit remote
```

## `shmem pull [remote]`

Pulls remote writes into the local DB. Default mode is delta-since-cursor, then a sweep of the projects shared with you; `--all` walks the entire remote dataset from time 0 (use after restoring from a backup or bootstrapping a fresh machine); it also applies every delete recorded in that walk, so it catches up on deletes made on your other machines. You rarely need it: CLI reads, a local `shmem-mcp`'s read tools and background ticker, and the prompt hook all run the same pull automatically (see [Sharing: when a machine syncs](/docs/sharing#when-a-machine-syncs)). If another sync is already running, `shmem pull` waits for it to finish.

```bash
shmem pull           # delta-since-cursor from default
shmem pull --all     # bootstrap a fresh machine
```

## `shmem config show`

One-shot diagnostic that prints every effective shmem setting with **provenance** (where each value came from). Useful when answers seem off and you need to see what shmem is actually using — provider, model, API key presence, caller identity, project route, DB path, remote sync state, cursor age, reachability. Pass `--json` for machine-readable output.

```bash
shmem config show          # human-readable, every dimension with source
shmem config show --json   # for monitoring / dashboards
```

Every value line shows the source — `~/.shmem/.env`, `shell env`, `auto-detect from API key`, `default`, or `cwd .shmem/project walk-up`. Provenance is the load-bearing piece: knowing the QA provider is "anthropic" isn't enough — knowing it came from auto-detect vs explicit .env is what lets you reason about config drift between machines.

## `shmem ignore [defaults | install]`

Show and manage your `.shmemignore` rules. With no subcommand, syncs them with your account (when signed in) and lists the files that apply, with rule counts and where they sync. shmem's credential filters are built in and always apply after your own rules.

```bash
shmem ignore                  # sync, then show your rules and the built-in ones
shmem ignore defaults         # print the built-in credential rules
shmem ignore install --force  # replace the global file with an empty one, ready to edit
```

See [Get Started](../shmemignore/) for the file format.

See [Get Started](../get-started/) for the full walkthrough and the "[Agents that span multiple directories](../cross-repo/#how-captured-memories-are-tagged)" section for the `--global` flow.

### Per-directory hook routing

`shmem hook user-message` / `response` / `tool-use` / `gemini-response` resolve the target project in this order on every invocation:

1. Walk up from the `cwd` field in the hook's JSON payload looking for a `.shmem/project` marker file. A marker counts only when it is a small regular file, not a symlink and not inside a symlinked `.shmem` directory, holding a single line that names a project, with no `/`, `\` or `..` path and no control characters, and, in a directory other users can write such as `/tmp`, one you own. Any other is passed over with a warning, and the walk goes on up.
2. If none is found, use `SHMEM_DEFAULT_PROJECT` (set in `~/.shmem/.env` or your shell).
3. Then `SHMEM_PROJECT` (deprecated for the `shmem` CLI; still honored for one release with a one-shot warning. Continues to be the canonical config mechanism for `shmem-mcp`).
4. Otherwise, fall back to the `default` project.

This means globally-installed hooks route correctly even across many directories in one session — create per-directory routing by running `shmem init` inside each project you want tracked separately.

### Duplicate hook registrations

Claude Code merges hook configs from every settings level (`~/.claude/settings.json`, the project's `.claude/settings.json`, and `.claude/settings.local.json`) and runs the matching hooks for each event, but runs an identical command only once. So a shmem hook registered at user level and again in a project with the same command, as `shmem init` did before v0.3.27, captures once; the project copy is redundant and can be deleted. When the two commands differ (an older binary path, or an explicit `--root` or `--caller-agent`), both run, and shmem dedupes at runtime: only the **most specific** registration captures, and the less specific invocation detects it and exits. For harnesses that run identical commands twice, sibling invocations race for an atomic per-event claim marker (under `~/.shmem/hook-dedup/`) and only the first captures. Set `SHMEM_HOOK_DEDUP=off` to disable, e.g. if two registrations intentionally write to different databases via env wrappers.

## shmem ask

Ask a question and get a grounded answer from memory. Runs the full question-answering pipeline.

```bash
shmem ask "What auth approach did we choose?"
```

Needs an LLM (see `shmem install`). With none configured locally, `ask` answers through the default remote's QA when one is configured (honoring `--project` and `--meta`; `--mine`, `--shared` and `--private` need a local LLM), and otherwise fails with a note on how to add one.

```
On February 12 you chose JWT over sessions, because the API needed to be
stateless [1].

Sources
  [1] Auth decision: JWT over sessions, API must stay stateless
      Feb 12 14:10 · api · github.com/acme/api
      8f2c1a3b…
```

### Sources

The answer cites the facts it relies on with inline markers like `[1]` or `[2][3]`, numbered in order of first appearance, and the Sources block after it lists each one:

- a short title: the fact's `title` metadata, else its first line, truncated;
- when it was written, its project, and the repository it was captured in — or `from <name>` for a teammate's fact (one that reached you through a shared space, or, on a server, any fact another account owns);
- its permalink on the dashboard when `shmem dashboard` is running for this store (`http://127.0.0.1:8706/#/fact/<id>`), otherwise the first characters of its fact id.

The dashboard holds your whole memory, so it answers only on `127.0.0.1`/`localhost` and only to a browser signed in to it. `shmem dashboard` prints a link with a token (`--open` opens it); the first visit signs that browser in until the dashboard stops, so the plain address and these permalinks work in it for that run. Open the printed link again after a restart. The token is kept in `~/.shmem/dashboard-token`, and scripts can send it as `Authorization: Bearer <token>`; to change it, delete the file and restart the dashboard. Browsers share cookies across every port on `127.0.0.1`, so while you're signed in, don't open pages from other local servers you don't trust.

Parts a fact doesn't have are left out. No Sources block is printed when the answer cites nothing, as when it comes from general knowledge. `--json` prints the answer, question type, fact count and a `citations` array (`n`, `fact_id`, `title`, `created`, `project`, `repo`, `from`, `url`) instead; through a remote that predates reporting it, `facts_consulted` is left out. An answer from a remote server's QA reads the server's structured result, so it prints the same way; a server too old to return one has its text printed as it came.

The dashboard's Ask page (`shmem dashboard`) shows the same answer with each marker as a link and a Sources list under it; clicking either opens the fact in full — content, time, source, project, author, and all of its metadata. Every fact has a permalink, `#/fact/<id>` on the dashboard's address, which opens it on its own page and survives a reload or a new tab; the markers and sources link to it, and `--json` and the dashboard's `/api/ask` give it as each citation's `url`. Answers from a remote server's QA carry no permalinks: the hosted server has no fact pages.

### Default scope

When you run `shmem ask` from inside a project directory — one with a `.shmem/project` marker reachable by walking up from `cwd` — retrieval is automatically scoped to that project. If the project has zero matches, `shmem ask` auto-broadens to all projects and prints `(no facts in project=<X> — broadened to all projects)` on stderr before answering. From a directory without a marker, ask searches every project.

This matches the way `git`, `npm`, and most other CLI tools behave: operate on the local thing unless told otherwise.

Override the auto-default with the flags below or with `SHMEM_DEFAULT_PROJECT=ALL` in your environment / `~/.shmem/.env`.

### Flags

| Flag | Description | Default |
|------|-------------|---------|
| `-t, --tree` | Path to MemoryDB directory | Active project |
| `-n, --max-facts` | Max facts to retrieve | `50` |
| `--now` | Override current time for temporal reasoning (see [Time arguments](#time-arguments)) | — |
| `--since` | Only consider facts after this time (see [Time arguments](#time-arguments)). A window counts back from `--now` when given. Needs an LLM on this machine, even when your account answers the rest | — |
| `-p, --project NAME` | Restrict to a specific project tag (explicit; no auto-broaden) | — |
| `--here` | Same as the auto-default but explicit; disables auto-broaden when empty | `false` |
| `--global` | Search every project (opt out of the auto-default current-project scope) | `false` |
| `--mine` | Restrict to facts the calling user authored (uses `SHMEM_CALLER_USER`). Needs an LLM on this machine, as do `--shared` and `--private` | `false` |
| `--shared` / `--private` | Restrict to shared-only or private-only facts | mixed |
| `--meta KEY=VALUE` | Only consider facts whose metadata matches, e.g. `stamp_repo=github.com/acme/billing` (see [Metadata filters](../mcp-server/#metadata-filters)) | — |
| `--json` | Print the answer and its citations as JSON | `false` |

The answer is written by the LLM you chose with `shmem install --provider`; else by the server you're signed in to, when it answers for its accounts (the hosted service does, with no API key); else by an LLM found on this machine. See [How shmem chooses a provider](../llm-providers/#how-shmem-chooses-a-provider).

## shmem query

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
| `--since` | Only include facts after this time (see [Time arguments](#time-arguments)) | — |
| `--before` | Only include facts before this time | — |
| `--meta KEY=VALUE` | Only include facts whose metadata matches, e.g. `stamp_branch=main` (see [Metadata filters](../mcp-server/#metadata-filters)) | — |
| `--full` | Show full fact content | Truncated |
| `--ids` | Output only fact IDs, one per line | `false` |

### Time arguments

Every `--since`, `--before`, and `--now` flag takes the same formats:

- a date, `YYYY-MM-DD` or `YYYY/MM/DD`, optionally with a time (`HH:MM` or `HH:MM:SS`, after a space or a `T`) and a time zone (`Z` for UTC, or an offset such as `-08:00`);
- a window back from now: a count of minutes, hours, days, or weeks (`30m`, `48h`, `7d`, `2w`), or a Go duration such as `1h30m`.

Times are in your local time zone, so `2026-12-01` is midnight where you are. To give a UTC time, add `Z` at the end of the time: `2026-12-01 09:30Z`. A bare date takes no time zone. A value in none of these forms is an error.

The [MCP tools](../mcp-server/#time-arguments) read the same forms as UTC instead, since a server cannot know an agent's time zone.

## shmem add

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

Caller identity is stamped from `SHMEM_CALLER_USER` and an agent label: `SHMEM_CALLER_AGENT` if set, otherwise the agent running the command (`claude-code` under Claude Code, `codex-cli` under Codex, `gemini-cli` under Gemini CLI, `pi` under Pi), otherwise `cli`.

## shmem whoami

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
[Author stamp vs. account identity](../mcp-server/#author-stamp-vs-account-identity).

## shmem stats

Summarize this machine's usage log: capture hook runs (saved, skipped by reason, failed) and reads (asks, recalls, abstentions, errors, latency), with how many reads were tied to an agent session.

```bash
shmem stats                       # everything recorded
shmem stats --since 7d            # the last week (or an RFC 3339 time)
shmem stats --session current     # this agent session
shmem stats --effectiveness       # add cite rate, uptake and read reach
shmem stats --json                # the full summary, for scripts
```

| Flag | Description |
|------|-------------|
| `--since` | Only activity since a duration ago (`7d`, `48h`, `90m`) or an RFC 3339 time |
| `--session` | Only this session id, or `current` (read from `SHMEM_SESSION_ID`, `CODEX_THREAD_ID` or `CLAUDE_CODE_SESSION_ID`) |
| `--project` | Only reads tagged with this project; hook runs carry no project |
| `--effectiveness` | Add uptake (share of judged asks the agent used) and read reach (sessions that read) |
| `--json` | Emit the full summary as JSON |

An ask is **used** when the agent's next few actions in the same session, within 15 minutes, reuse rare words or identifiers that came from the facts its answer cited, rather than from the question, the prompt, or the agent's own actions just before the ask; further shmem calls, which repeat stored facts, don't count as actions. Uptake is a heuristic based on word overlap, not a judgement of whether the answer helped; an ask with too little to go on is counted as undetermined. An ask made outside an agent session is not assessed. The used count is shown once some ask has been judged used or not used, so a 0 there never means "not judged yet".

In `--json`, `asks_used` counts used asks, and `asks_not_used`, `asks_uptake_undetermined` and `asks_uptake_pending` account for the other asks that cited a fact (`asks_cited`); `effectiveness` holds `uptake_rate`, and `cite_rate`, the share of asks whose answer cited a fact. A usage log written before uptake was recorded shows no uptake: the uptake keys and `uptake_rate` are `null` until shmem next writes to it.

The log lives in the store's own database and never syncs. The summary shows counts and timings only. Rows older than [`SHMEM_LOG_RETENTION`](../environment/) are pruned.

## shmem statusline

Print one line about the current session's memory, for an agent harness's status bar. Claude Code runs it as its `statusLine` command after each message, passing the session on stdin.

`shmem statusline on` sets it as Claude Code's status line if no other status line is configured (as [`shmem install --statusline`](#shmem-install) does); with your own, it leaves yours alone and prints the setting to add instead. `shmem statusline off` removes shmem's, and later installs don't add it back.

```
shmem ● 42 saved · 3 asks (1 used) · 4 recalls
```

The used count appears once one of the session's asks has been judged used or not used (see [`shmem stats`](#shmem-stats)). The mark is green normally, a yellow `!` after a capture failure in the last 30 minutes, and a hollow `○` while incognito (`SHMEM_INCOGNITO`) is on. It never fails: on any error it prints `shmem`. `NO_COLOR` or `SHMEM_STATUSLINE_COLOR=off` turns colour off. It reads only the local usage log and makes no network call.

`--root DIR` reads the store under that data root. Install adds it when you install with a custom `SHMEM_ROOT`, as it does for the hooks, because Claude Code runs the status line without your shell's environment.

## shmem delete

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

## shmem import

Import existing history: agent transcripts, ChatGPT exports, GitHub, files. See [shmem import](../cli-import/).

## shmem gateway serve

Capture traffic from an LLM gateway. See [shmem gateway serve](../cli-gateway/).

## shmem admin

Status, models, projects, groups and other maintenance commands. See [shmem admin](../cli-admin/).

## shmem docs

Open the shmem documentation in your browser. Serves the embedded docs site on localhost.

```bash
shmem docs
```

## Global flags

Available on all commands:

| Flag | Description | Default |
|------|-------------|---------|
| `--model` | LLM model name | Provider-specific |
| `--ollama-url` | Ollama server URL | `http://localhost:11434` |
| `-v, --verbose` | Enable verbose output | `false` |
| `--version` | Print version | — |
