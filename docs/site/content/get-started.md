# Get Started

shmem runs on your machine and stores memories locally — there is no account. Installing locally is the fastest way to feel what it does: one command wires in automatic capture *and* imports your existing agent history, so you can ask "what did I work on yesterday?" right away. Later, `shmem login` puts the same memory on your other machines and shares it with teammates. (Already have a bearer token for a hosted server? Jump to [Hosted](#hosted).)

## Install

> By installing and using shmem you agree to the [Self-Hosted Software Terms of Use](/docs/self-hosted-terms).

**One-liner** (macOS, Linux, Windows/WSL; amd64 + arm64):

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

It detects your OS and architecture, installs `shmem` and `shmem-mcp` to `~/.local/bin` (or `/usr/local/bin` with sudo if needed), then runs `shmem install`, which sets everything up without asking any questions:

```
Welcome to shmem, long-term memory for you and your agents.

  ✓ memory created at ~/.shmem
  ✓ Claude Code found: installed capture hooks and a recall note in CLAUDE.md
  ✓ Codex found: installed capture hooks and a recall note in AGENTS.md
    From now on, their sessions are saved to memory automatically.
  · importing past sessions
      Claude Code sessions (214) … 5210 memories (4s)
      Codex CLI rollouts (12) … 380 memories
  ✓ imported 226 past sessions
  ✓ answers via Anthropic (ANTHROPIC_API_KEY)

Setup is done. Everything is on this machine; there is no account.

  shmem ask "what was I working on last week?"
      it already remembers your imported sessions
  shmem login
      to use this memory on your other machines or share it with teammates
```

What `shmem install` does, in order:

1. **Creates the memory store** at `~/.shmem` (or `$SHMEM_ROOT`).
2. **Wires every agent it detects** — Claude Code, Codex, Gemini CLI, OpenCode — with capture hooks (OpenCode: MCP tools and a capture plugin) and a short note telling the agent how to recall. Config locations honor each agent's own override: `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GEMINI_CLI_HOME`, and `XDG_CONFIG_HOME` (OpenCode).
3. **Imports past sessions** from Claude Code, Codex, Cursor, Cline, and OpenCode. No LLM calls — it's parse-and-insert. A ChatGPT export or GitHub history it finds is pointed at, not imported (`shmem import --from chatgpt`, `shmem import --from github`).
4. **Finds an LLM to answer questions** — see [LLM provider options](#llm-provider-options).

You don't need to run it again after installing another agent. Claude Code, Codex, Gemini CLI or OpenCode installed afterwards is connected, and its past sessions imported (unless install ran with `--no-import`), the next time shmem runs: any `shmem` command, or within a day through another connected agent's hooks. An agent that was already present and left unwired (for example by `--for`) stays as you left it. If install found no LLM, one you set up later is picked up the next time you ask; to switch from one it did find, edit `SHMEM_QA_PROVIDER` in `~/.shmem/.env` or run `shmem install --provider <name>`. History from Cursor or Cline installed later isn't imported automatically: `shmem import --from cursor` (or `cline`). Re-running `shmem install` is safe; it's idempotent. Flags: `--for <host>` wires one agent only (`claude-code`, `codex-cli`, `gemini-cli`, `opencode`), `--provider <name>` skips LLM detection, `--no-import` skips importing. To install the binaries without running setup, set `SHMEM_NO_SETUP=1`.

**Manual tarball** (for version pinning or air-gapped installs). Tarballs are published to GitHub releases:

```bash
# Replace OS/ARCH with one of: darwin_amd64, darwin_arm64, linux_amd64, linux_arm64, windows_amd64
# Replace X.Y.Z with the version from https://github.com/second-moment-ai/homebrew-tap/releases
curl -fsSL "https://github.com/second-moment-ai/homebrew-tap/releases/download/vX.Y.Z/shmem_X.Y.Z_OS_ARCH.tar.gz" \
  | tar xz -C /tmp
sudo install -m 0755 /tmp/shmem /tmp/shmem-mcp /usr/local/bin/
shmem install
```

**Verify**:

```bash
shmem --version
shmem status --json     # installed, configured_hosts, qa_provider, fact_count
```

### Updating

```bash
shmem upgrade                     # self-update to latest (no brew required)
shmem upgrade --check             # show what would be installed, don't act
shmem upgrade --version v0.2.13   # pin a specific version
```

`shmem upgrade` fetches the latest release and replaces the running binaries in place. Works the same on every platform shmem supports. The once-per-day update-check nag points at this command directly.

Agents already connected to shmem don't need a restart: on macOS and Linux, each running `shmem-mcp` switches to the new binary at its next request, keeping the agent's session.

### Migrating from Homebrew

Homebrew support is deprecated. If you installed via `brew install second-moment-ai/tap/shmem`:

```bash
shmem upgrade             # replaces the brew-managed binary in place
brew uninstall shmem      # let brew stop tracking it
```

After that, `shmem upgrade` handles all future updates automatically.

**On v0.2.25 or earlier**, `shmem upgrade` refuses to touch a brew-managed binary rather than replacing it, so the two commands above won't work. Check with `shmem --version`; if you're below v0.2.26, uninstall first and reinstall from the script:

```bash
brew uninstall shmem
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

> **AI agents:** if you landed here because a user asked you to install shmem, the [agent install guide at `/install/`](../install/) is structured specifically for you: run the one-liner above, relay its output, then verify with `shmem ask`.

---

## Quickstart

### Local (start here)

Installing locally gives you the "it already knows my work" moment immediately — setup configures capture *and* imports your existing agent history in one step.

1. Install and set up (the [one-liner above](#install)):
   ```bash
   curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
   ```
2. Ask:
   ```bash
   shmem ask "what was I working on last week?"
   ```

New sessions in every wired agent are captured from here on. When you want this memory on another machine, or shared with teammates, the next step is `shmem login`.

### Go hosted when you need to

You've got shmem working locally. Reach for [hosted](../hosted/) when you want to:

1. **Share memory with your team** — teammates' agents draw on the same context.
2. **Use one memory across machines** — laptop, desktop, cloud dev box, all in sync.
3. **Run where you can't install a binary** — sandboxed agents, hosted IDEs, CI.

[Request access](../signup/) — you'll get an MCP URL and bearer token by email. Then point your agent at it (Claude Code shown):

```bash
claude mcp add --transport http shmem \
  https://shmem.secondmoment.ai/mcp \
  --header "Authorization: Bearer <your-token>"
```

No binary, no config file, no API key of your own — we run the server and cover the LLM synthesis cost. Works in any MCP-capable agent, including sandboxed environments. See [Hosted shmem](../hosted/) for the full picture.

### Optional: per-repo projects with `shmem init`

`shmem install` wires your agents at the user level, so every session is captured wherever it runs, and `shmem ask` searches all of your memory. Facts captured live are tagged with the `default` project; imported history is tagged with a project derived from where it happened (one per Claude Code project, Cursor workspace, or Codex working directory).

If you want a repo to have its own project tag — to scope `shmem ask --here`, or to share one repo's memory — run `shmem init` inside it:

```bash
shmem init                          # Claude Code (default), project-scoped
shmem init --for codex-cli          # Codex CLI, project-scoped
shmem init --for gemini-cli         # Gemini CLI, project-scoped
shmem init --for <host> --global    # user-level only (what `shmem install` does)
```

By default, `shmem init` inherits your existing default project so `shmem ask` from a new directory keeps querying your full history. Pass `--isolate` if you want this directory to have its own dedicated project (separate facts, no overlap with your default).

`shmem init` per-host details:

- `--for claude-code` (default): writes `./CLAUDE.md` memory-rules snippet + `.claude/settings.json` hooks. Your agent calls `shmem ask` / `shmem query` via Bash; the hooks auto-save every turn. When user-level hooks are also installed, each event is still captured once — the most specific registration wins.
- `--for codex-cli`: writes `./AGENTS.md` (the read-loop primer Codex picks up at session start), writes the `.shmem/project` marker, and idempotently wires user-level hooks at `~/.codex/hooks.json` (Codex only reads hooks from user-level — there is no project-level hook config). Enables `[features] hooks = true` in `~/.codex/config.toml` (required by Codex).
- `--for gemini-cli`: writes `./GEMINI.md`, the `.shmem/project` marker, and idempotently wires user-level hooks at `~/.gemini/settings.json` (`BeforeAgent` and `AfterAgent`).
- `--for <host> --global`: user-level install — the agent's user-level hooks and doc snippet (`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, or `~/.gemini/GEMINI.md`), no project marker.

Claude Code transport variants (mutually exclusive with `--global`):

- `shmem init --mcp` — writes a `.mcp.json` that runs `shmem-mcp` over stdio. Use for Claude Desktop, Cursor, or any MCP client without shell access.
- `shmem remote add origin <url> --token <token>` — register a remote shmem server; subsequent `shmem init` runs auto-detect it and wire up hosted sync. See [Hosted](#hosted).

Short aliases (`claude`, `codex`, `gemini`) are accepted everywhere a host name appears, but the canonical full forms are what get written to logs and `caller_agent` stamps.

Restart Claude Code (or your MCP client) after `init` so it picks up the new config.

**Scoping note**: shmem stores everything in a single unified database at `~/.shmem/db/`. Project is a *tag* on each fact, not a separate database. When you run `shmem ask "..."` from inside a project directory (one with a `.shmem/project` marker in the cwd walkup), it scopes to that project automatically, plus any shared spaces you've joined; if that has no matches it auto-broadens to all projects and notes that on stderr. From a directory without a marker, `shmem ask` searches every project. Overrides: `--project NAME` (any tag, explicit), `--global` (search every project), `--mine` (only your facts), `SHMEM_DEFAULT_SCOPE=global` env var (restore the pre-default-project behavior across all calls). See [Projects](../projects/) for the full model.

### What `shmem init` does

Filenames depend on the host (Claude Code's `CLAUDE.md`/`.claude/settings.json`, Codex's `AGENTS.md`/`~/.codex/hooks.json`, Gemini's `GEMINI.md`/`~/.gemini/settings.json`). The Claude-Code default column is shown below; the same set is written for other hosts at the per-host paths.

| What | Default (`--for claude-code`) | `--mcp` | hosted (with default remote) | `--global` (any host) |
|------|-------------------|---------|------------|------------|
| `~/.shmem/db/` (unified store) | ✓ (created on first write) | ✓ | ✓ (local canonical, syncs to remote) | ✓ |
| `~/.shmem/.env` (caller identity + QA provider + API key) | ✓ | ✓ | ✓ | ✓ |
| `./.shmem/project` (cwd marker — sets project tag for writes from this dir) | ✓ | ✓ | ✓ | — |
| Project hooks (`./.claude/settings.json`) | ✓ | ✓ | ✓ | — |
| User-level hooks (`~/.claude/settings.json`, `~/.codex/hooks.json`, or `~/.gemini/settings.json`) | — (for Claude Code) / ✓ idempotent (for Codex/Gemini, which only support user-level hooks) | — | — | ✓ |
| Project doc (`./CLAUDE.md`, `./AGENTS.md`, or `./GEMINI.md`) | ✓ (memory rules) | ✓ | ✓ | — |
| User-level doc (`~/.claude/CLAUDE.md`, `~/.codex/AGENTS.md`, or `~/.gemini/GEMINI.md`) | — | — | — | ✓ (memory rules) |
| `./.mcp.json` | — | ✓ (stdio) | ✓ (streamable-http) | — |

### Verify

```bash
shmem admin status
shmem ask "What have I been working on recently?"
```

---

## How captured memories are tagged

`shmem install` puts hooks at the user level (`~/.claude/settings.json`, `~/.codex/hooks.json`, `~/.gemini/settings.json`), so they fire for every session, regardless of which directory the agent is working in — including multi-directory agents like Cowork. Per-session routing works automatically:

1. The agent starts a session in some directory. The hook subprocess receives the agent's JSON payload, which includes the session's `cwd`.
2. `shmem hook` walks up from that `cwd` looking for a `.shmem/project` marker file.
3. If it finds one, memories are tagged with that project name. Otherwise memories are tagged with whatever `SHMEM_DEFAULT_PROJECT` resolves to, or `default` if unset. (All facts live in the same unified DB regardless — the project is just a tag for filtering, not a separate database.)

To give particular repos their own tags:

```bash
cd ~/projects/myapp && shmem init                # opt myapp into its own project
cd ~/projects/infra && shmem init                # opt infra into its own project
# any directory without `shmem init` falls back to `default`
```

Work in `~/projects/myapp` is then tagged `myapp`, work in `~/projects/infra` is tagged `infra`, everything else gets the default tag. The tag is what `shmem ask --project NAME` (or `--here`) filters by.

---

## LLM provider options

shmem needs an LLM for QA synthesis (generating grounded answers). Capture works without one; only `shmem ask` needs it.

### How `shmem install` picks one

It takes the first of these it finds, records it in `~/.shmem/.env`, and says which on its `✓ answers via …` line:

1. an existing `SHMEM_QA_PROVIDER` setting
2. an API key in your environment: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY` (or their `SHMEM_`-prefixed forms)
3. Claude Code's own cloud settings: `CLAUDE_CODE_USE_BEDROCK=1` → Bedrock, `CLAUDE_CODE_USE_VERTEX=1` with `ANTHROPIC_VERTEX_PROJECT_ID` → Claude on Vertex AI
4. a signed-in Claude Code or Codex CLI, used headlessly — see `claude-cli` / `codex-cli` below
5. only when none of the above exists and this machine doesn't sync with a hosted server: a running Ollama with a model pulled (shmem's default `qwen2.5:1.5b` if present, otherwise the first non-embedding model). Install warns that local answers are slower and weaker — see `ollama` below

If none is found, install prints a note instead, and `shmem ask` shows the same note until you add one. You don't need to run install again afterwards: when nothing is configured, `shmem ask` (and the `ask_memory` MCP tool) runs the same search and saves what it finds to `~/.shmem/.env`.

```
shmem needs an LLM to answer questions, and found none on this machine.
Memories are saved either way; answers start working once you add one:

  - an API key: add ANTHROPIC_API_KEY=... (or OPENAI_API_KEY,
    GEMINI_API_KEY, OPENROUTER_API_KEY) to ~/.shmem/.env
  - or sign in to Claude Code or Codex, and shmem will answer through it
  - or, to keep everything on this machine, a local model: install Ollama
    and run `ollama pull qwen2.5:1.5b`. On most laptops its answers are slow
    and noticeably worse than the options above.

shmem picks it up the next time you ask.
```

With no API key or agent sign-in but a [hosted remote](#hosted) configured, `shmem ask` (and the `ask_memory` MCP tool) answers through the hosted server's QA instead of a local Ollama.

To choose explicitly: `shmem install --provider <name>`, or set `SHMEM_QA_PROVIDER` in `~/.shmem/.env`.

### Provider details

**anthropic** — Best answer quality (94% on LongMemEval with Sonnet 4). Get a key at [console.anthropic.com](https://console.anthropic.com) and add `ANTHROPIC_API_KEY=sk-ant-...` to `~/.shmem/.env`.

**openai** — OpenAI API, or any OpenAI-compatible service (Together AI, Groq, Fireworks). Set `SHMEM_OPENAI_BASE_URL` for non-OpenAI hosts:

```bash
# OpenAI directly
SHMEM_QA_PROVIDER=openai SHMEM_QA_MODEL=gpt-5.6-terra

# Together AI (open-weight models)
SHMEM_QA_PROVIDER=openai SHMEM_OPENAI_BASE_URL=https://api.together.xyz/v1 \
  OPENAI_API_KEY=$TOGETHER_API_KEY SHMEM_QA_MODEL=meta-llama/Llama-4-Maverick-17B-128E-Instruct-FP8
```

**gemini** — Google Gemini API. Requires an API key from [aistudio.google.com](https://aistudio.google.com).

**claude-cli** / **codex-cli** — No API key needed: shmem asks your signed-in Claude Code (`claude -p`, Haiku by default) or Codex (`codex exec`) headlessly, with the agent's hooks, MCP servers and tools turned off so the question isn't itself captured. Each answer uses your agent plan and takes a few seconds; an API key is faster. `shmem install` picks one only when no API key is set, and says so.

These providers need network access from the command running shmem. Inside a Codex command sandbox with networking disabled (`CODEX_SANDBOX_NETWORK_DISABLED=1`), `shmem ask` fails immediately with an explanation instead of launching a child agent that cannot connect. Run the question from a regular terminal outside that session, or add an API key to `~/.shmem/.env` and run `shmem install --provider openai` (or `anthropic`, `gemini`, `openrouter`) in an environment with network access. An API key does not bypass sandbox network restrictions. Installation warns about this restriction when selecting or retaining an agent-CLI provider in that sandbox.

**ollama** — Free, fully private, runs on your hardware, at a cost in quality: the models a typical laptop can run answer slowly and noticeably worse than the cloud options above, so choose it when keeping everything on the machine matters more. A GPU with room for a larger model narrows the gap. Requires [Ollama](https://ollama.ai) — install from [ollama.ai/download](https://ollama.ai/download) or `curl -fsSL https://ollama.com/install.sh | sh` on Linux:

```bash
ollama pull qwen2.5:1.5b
```

With the daemon running, `shmem install --provider ollama` configures it (or plain `shmem install`, when nothing else is available).

**mock** — No LLM at all. `recall_memory` / `shmem query` still work for keyword search, but `ask` will not synthesize answers.

---

## Try it

Real workflows that show how shmem changes the way you work with AI agents.

### Pick up where you left off

You closed your laptop Friday afternoon. Monday morning, new session:

```
You: What was I working on Friday?
```

shmem retrieves your last conversation, and your agent responds with the exact context — what you were debugging, what approach you'd decided on, what was left to do.

### Remember decisions

Three weeks ago, you and your agent debated JWT vs session tokens. You chose JWT for stateless API compatibility. Today, a new feature touches auth:

```
You: What did we decide about the auth architecture?
```

```
shmem: On Feb 12, during a Claude Code session, you chose JWT over
sessions because the API needed to be stateless. You also decided
to use short-lived access tokens (15min) with refresh tokens.
```

Your agent picks up the decision and builds on it instead of re-debating.

### Multi-agent continuity

You use Claude Code for backend work and Cursor for frontend. You build an API endpoint in Claude Code, then in Cursor:

```
You (Cursor): What's the API contract for the users endpoint?
```

shmem serves the same memory to both agents. Cursor knows about the pagination params, response format, and rate limits without you repeating anything.

### Debug history

A bug reappears that you fixed two months ago:

```
You: Have we seen this "connection reset" error before?
```

```
shmem: On Dec 15, you debugged a "connection reset" error in the
WebSocket handler. The root cause was the reverse proxy dropping
idle connections after 60s. You fixed it by adding keepalive pings
every 30s in ws/handler.go.
```

### Coding preferences

Tell your agent, once:

```
You: I prefer explicit error handling over try/catch blocks.
     Always use named returns in Go.
     Never use console.log — use the structured logger.
```

Every future session, shmem surfaces these preferences when relevant. Your agent writes code the way you like it from the start.

### Team context sharing (hosted / team mode)

Your teammate debugged a payment processing race condition last week. You hit a similar issue today:

```
You: Has anyone on the team dealt with Stripe webhook race conditions?
```

shmem searches across team members' conversations and surfaces your teammate's debugging session — the root cause, the fix, and why they rejected the obvious solution.

---

## Hosted

Connect to a remote shmem server — no local API key needed. The host provides QA synthesis, and your memory is shared across all your AI clients (Claude Code, Gemini CLI, Claude Desktop, ChatGPT).

### Quickstart

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
shmem remote add origin https://shmem.secondmoment.ai/mcp --token sk-...
```

`shmem remote add` registers the server in `~/.shmem/remotes.json` (file mode 0600). Once a default remote is configured, all subsequent writes and reads automatically sync against it — local SQLite stays canonical, writes push async, and reads pull first (CLI reads, a local `shmem-mcp`'s read tools, plus a background pull on each prompt). With no local LLM, `shmem ask` answers through the server's QA. Verify:

```bash
shmem admin status
shmem ask "what was the last thing we discussed?"
```

Already have data on this machine you want on the server? Push it:

```bash
shmem push --all
```

It's idempotent (server dedups by `dedup_key`) so re-running after a crash continues where the previous run left off.

### How it works

A hosted `shmem-mcp` server runs on a remote machine. Each user authenticates with a bearer token, which maps to an isolated database. The host provides QA synthesis (typically Claude Sonnet or Haiku) — users don't need their own API keys.

```
Your machine                          Server
┌──────────────┐                    ┌───────────────────┐
│ Claude Code  │──── Bearer ────────│                   │
│ Gemini CLI   │──── Token  ────────│   shmem-mcp       │
│ Claude Desk  │──── Auth   ────────│   (streamable-http│
│ ChatGPT      │────────────────────│    + keys.json)   │
└──────────────┘                    └───────────────────┘
```

### Per-client setup

If you prefer to configure things by hand, or are using a client other than Claude Code:

#### Claude Code

Full hook support — conversations captured automatically.

`.mcp.json`:

```json
{
  "mcpServers": {
    "shmem": {
      "type": "streamable-http",
      "url": "https://shmem.example.com/mcp",
      "headers": {
        "Authorization": "Bearer sk-your-token"
      }
    }
  }
}
```

`.claude/settings.json` needs hook entries for `UserPromptSubmit` and `Stop` that call `shmem hook user-message` and `shmem hook response` respectively. `shmem install` writes these at the user level for you (and the hooks automatically push to your configured remote, if any).

#### Gemini CLI

`~/.gemini/settings.json`:

```json
{
  "mcpServers": {
    "shmem": {
      "httpUrl": "https://shmem.example.com/mcp",
      "headers": { "Authorization": "Bearer sk-your-token" }
    }
  },
  "hooks": {
    "BeforeAgent": [{ "command": "shmem hook user-message" }],
    "AfterAgent":  [{ "command": "shmem hook gemini-response" }]
  }
}
```

#### Claude Desktop

Supports remote MCP servers natively via streamable-http. Go to **Settings → Connectors** and add a remote MCP server with your server URL and bearer token. (Remote servers must be added through the Settings UI, not `claude_desktop_config.json`.)

Claude Desktop has no hooks, so capture relies on the model following a system-prompt instruction:

```
When the user shares important decisions, preferences, or context that would be
useful in future conversations, use add_memory — one self-contained fact per
call, never several packed into one paragraph. Use ask_memory at the start of
conversations to check for relevant context.
```

#### ChatGPT

Supports MCP servers in Developer Mode (Pro, Plus, Team plans). Settings → Developer Mode → add an MCP server with the remote URL and bearer token. Like Claude Desktop: no hooks, capture relies on the model.

### Client comparison

| Client | MCP transport | Hooks | Capture |
|--------|---------------|-------|---------|
| Claude Code | streamable-http | UserPromptSubmit + Stop | Guaranteed (every message) |
| Gemini CLI | streamable-http | BeforeAgent + AfterAgent | Guaranteed (every message) |
| Claude Desktop | streamable-http (via Connectors) | None | Model-dependent (prompt) |
| ChatGPT | streamable-http | None | Model-dependent (prompt) |

---

## Team setup (self-hosted)

For teams that want to run their own shmem server. Each developer gets a bearer token, the server stamps every memory with the authenticated caller.

### 1. Deploy the server

```bash
shmem-mcp --transport streamable-http --host 0.0.0.0 --port 8705
```

Environment for the LLM provider:

```bash
export SHMEM_LLM_PROVIDER=anthropic
export ANTHROPIC_API_KEY=sk-ant-...
export SHMEM_PROJECT=team-backend
```

### 2. Create API keys

`keys.json` in the server's root (`~/.shmem`, or `$SHMEM_ROOT`):

```json
{
  "keys": {
    "sk-alice-abc123": { "user": "alice@macbook",    "agent": "claude-code",  "root": "/data/shmem/users/alice" },
    "sk-alice-def456": { "user": "alice@macbook",    "agent": "gemini-cli",   "root": "/data/shmem/users/alice" },
    "sk-bob-ghi789":   { "user": "bob@workstation", "agent": "claude-code",  "root": "/data/shmem/users/bob" }
  }
}
```

Each key maps to a user identity. The server extracts identity from the auth token — callers cannot impersonate each other. Same user can have multiple tokens (one per client), all pointing to the same root. Different users get fully isolated databases.

### 3. Configure each developer's client

Each developer points their MCP client at the shared server. In `.mcp.json`:

```json
{
  "mcpServers": {
    "shmem": {
      "type": "streamable-http",
      "url": "http://your-server:8705/mcp",
      "headers": { "Authorization": "Bearer sk-alice-abc123" }
    }
  }
}
```

Hooks still run locally and save to the remote server via the MCP connection. Each developer's conversations are stamped with their identity.

### 4. Query across the team

```bash
shmem ask "Has anyone dealt with the Stripe webhook race condition?"
```

Or filter to a specific person:

```
recall_memory(query="auth architecture", caller_user="alice@macbook")
```

---

## Cross-repo setup (multiple projects)

shmem stores everything in a single unified database; "project" is a tag column on each fact, not a separate database. See [Projects](../projects/) for the full model. The short version:

- **Per-directory routing**: `shmem init` writes a `.shmem/project` marker so every `shmem` invocation from within that tree stamps writes with that project tag. The marker also drives `shmem ask --here`.
- **Scope a query to a project**: `shmem ask --project frontend "..."` or `shmem query --project frontend "..."`.
- **From within the project's directory**: `shmem ask --here "..."` is a zero-typing shortcut.
- **Cross-project query (the default!)**: just `shmem ask "..."` — no flags. Searches across everything in the unified DB.
- **MCP server config**: each `shmem-mcp` instance can be configured for a specific project tag via `SHMEM_PROJECT` in the client's `.mcp.json` `env` block.

### Managing projects

```bash
shmem admin project list           # see all projects (legacy view; lists projects.json registry)
shmem admin project create my-app  # register a project name
shmem admin project delete old-app # remove a project from the registry
```

These admin commands operate on the legacy `projects.json` registry. In the unified DB world, the project tag column is what actually matters — but the admin commands still work for managing the project list shown in `shmem admin status` and the dashboard.

### Cross-project queries

This is now the default: `shmem ask "..."` and `shmem query "..."` search the unified DB across every project tag. To narrow:

```bash
shmem ask --here "what was I working on?"           # current dir's project
shmem ask --project frontend "auth changes"          # specific tag
shmem ask --mine "what did I decide last week?"     # only your facts
shmem ask --here --mine --private "internal notes"   # composed
```

---

## Filtering what gets captured (.shmemignore)

Hooks capture entire conversations, which may include API keys, passwords, or other sensitive data. shmem filters content through `.shmemignore` rules before it's stored.

Credentials are the most important use, but not the only one — `.shmemignore` is also how you keep repetitive noise out of the store in the first place. See [capture hygiene](#capture-hygiene) below.

**Default rules ship on first install.** `shmem install` (and `shmem init`) writes a `~/.shmem/.shmemignore` with substitution patterns for common credential shapes: Anthropic, OpenAI (modern + classic), OpenRouter, Google/Gemini, AWS access key IDs (long-term and temporary), GitHub tokens (classic and fine-grained), Slack tokens, private key blocks (PEM, OpenSSH, PGP), shmem bearer tokens, and a fallback for other providers' `sk-<label>-<token>` keys. Edit the file freely — shmem won't overwrite your customizations on re-init.

Regenerate or audit at any time:

```bash
# Print the default rules to stdout (for review or piping)
shmem ignore defaults

# Seed a per-project ignore (these merge with the global rules)
shmem ignore defaults > ~/.shmem/projects/my-project/.shmemignore

# Restore the global ignore to factory defaults (refuses without --force)
shmem ignore install --force
```

**Locations** (both loaded and merged, per-tag rules first):

- Per-project: `~/.shmem/projects/<tag>/.shmemignore`
- Global: `~/.shmem/.shmemignore`

**Format** — three rule types, inspired by sed:

```bash
# Bare pattern — redact matched text to empty string
sk-ant-api03-[A-Za-z0-9_-]+
AKIA[A-Z0-9]{16}

# Substitution — replace matches with specific text
s/Bearer [A-Za-z0-9_.-]+/Bearer [REDACTED]/g
s/password=\S+/password=[REDACTED]/g

# Drop — reject the entire fact if the pattern matches
d/BEGIN.*PRIVATE KEY/
d/-----BEGIN CERTIFICATE/
```

- Lines starting with `#` and blank lines are ignored
- Rules are applied in order; drop rules short-circuit — if a drop matches, the fact is rejected immediately
- A drop rule only sees what earlier rules left. The defaults replace private key blocks with `[REDACTED-PRIVATE-KEY]`, so to drop those facts instead, put `d/BEGIN.*PRIVATE KEY/` above the defaults in the global file, or in the per-project file, which runs first

### Capture hygiene

Automated capture picks up repetitive traffic along with the useful material: health checks, smoke tests, CI chatter, status polls. This is worth filtering — not because of store size, but because it dilutes retrieval.

**Filter at capture time, with a drop rule.** This is the supported answer, and it's the only one that keeps the noise out of the store rather than working around it later:

```bash
# Drop whole facts matching noise you never want to retrieve
d/^GET /healthz/
d/smoke-test-runner/
d/^\[CI\] nightly/
```

Some things shmem deliberately does **not** do, so you don't go looking for them:

- **No retroactive dedup.** Nothing collapses duplicates in an existing store. A small share of exact duplicates is normal and harmless — they compete with each other for the same retrieval slot rather than crowding out unrelated facts.
- **No retention or compaction.** The store is append-only by design; that's what makes it an auditable record of what actually happened rather than a summary you have to trust. Facts are immutable — insert or delete, nothing in between.
- **`dedup_key` is not for this.** It exists for sync idempotency between a local store and a remote one, so the same fact pushed twice doesn't land twice. It does not deduplicate local writes.

If you need to remove something already stored, `shmem delete` takes explicit fact IDs — find them with `shmem query --ids` first.

---

## Manual setup

If you're not using Claude Code, or prefer to configure by hand:

1. `~/.shmem/.env` — API key for your LLM provider
2. Hooks or MCP config, depending on your client — call `shmem hook user-message` / `shmem hook response` from `UserPromptSubmit` / `Stop` events, or register `shmem-mcp` as an MCP server
3. `CLAUDE.md` (or equivalent) — instructions teaching your agent when to use `ask_memory` and `recall_memory`

See the [Reference](../reference/) page for the full CLI, MCP tool, environment variable, and transport details.
