# Get Started

shmem runs on your machine and stores memories locally — there is no account. Installing locally is the fastest way to feel what it does: one command wires in automatic capture *and* imports your existing agent history, so you can ask "what did I work on yesterday?" right away. Later, `shmem login` signs you in to an account, which puts the same memory on your other machines and in the Claude app, and lets you share it with teammates. (Already have an account? Jump to [Hosted](#hosted).)

## Install

> By installing and using shmem you agree to the [Self-Hosted Software Terms of Use](/docs/self-hosted-terms).

> **Installed with Homebrew?** Homebrew is deprecated. Check `shmem --version`. On v0.2.25 or earlier, run `brew uninstall shmem` *before* the one-liner below, because those versions refuse to be replaced. On v0.2.26 or later, see [Migrating from Homebrew](#migrating-from-homebrew).

**One-liner** (macOS, Linux, Windows/WSL; amd64 + arm64):

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
```

It detects your OS and architecture, installs `shmem` and `shmem-mcp` to `~/.local/bin` (or `/usr/local/bin` with sudo if needed), then runs `shmem install`, which sets everything up without asking any questions:

```
Welcome to shmem, long-term memory for you and your agents.

  ✓ memory created at ~/.shmem
  ✓ Claude Code found: installed capture hooks, memory tools (MCP) and a recall note in CLAUDE.md
  ✓ Codex found: installed capture hooks, memory tools (MCP) and a recall note in AGENTS.md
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
2. **Wires every agent it detects** — Claude Code, Codex, Gemini CLI, OpenCode — with capture hooks (OpenCode: a capture plugin), shmem's memory tools as a user-level MCP server, and a short note telling the agent how to recall. Config locations honor each agent's own override: `CLAUDE_CONFIG_DIR`, `CODEX_HOME`, `GEMINI_CLI_HOME`, and `XDG_CONFIG_HOME` (OpenCode).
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

### Sign in when you need to

You've got shmem working locally. Sign in to a [hosted](../hosted/) account when you want to:

1. **Use one memory across machines** — laptop, desktop, cloud dev box, all in sync.
2. **Use it in the Claude app** — the [shmem connector](../claude-app/) answers from the same account.
3. **Share memory with your team** — teammates' agents draw on the same context.

```bash
shmem login
```

It opens your browser to sign in and uploads this machine's memory to your account. Hosted access is invite-only for now: [request access](../signup/), then sign in with that email. See [Hosted](#hosted) below for new machines, SSH, and other servers.

### Optional: per-repo projects with `shmem init`

`shmem install` wires your agents at the user level, so every session is captured wherever it runs, and `shmem ask` searches all of your memory. Facts captured live are tagged with the `default` project; imported history is tagged with a project derived from where it happened (one per Claude Code project, Cursor workspace, or Codex working directory).

If you want a repo to have its own project tag — to scope `shmem ask --here`, or to share one repo's memory — run `shmem init` inside it:

```bash
shmem init              # project named after the directory
shmem init my-app       # or name it
```

It writes `.shmem/project` and nothing else: no hooks, agent docs or MCP config in the repo, since `shmem install` already set those up for your user. Commit the file and teammates' sessions in the repo land in the same project. On a machine where shmem isn't set up yet, `init` runs `shmem install` first.

**Scoping note**: shmem stores everything in a single unified database at `~/.shmem/db/`. Project is a *tag* on each fact, not a separate database. When you run `shmem ask "..."` from inside a project directory (one with a `.shmem/project` marker in the cwd walkup), it scopes to that project automatically, plus any shared spaces you've joined, what teammates wrote into projects you've shared, and memory saved with no project, such as what the Claude app saves; if that has no matches it auto-broadens to all projects and notes that on stderr. From a directory without a marker, `shmem ask` searches every project. Overrides: `--project NAME` (any tag, explicit), `--global` (search every project), `--mine` (only your facts), `SHMEM_DEFAULT_SCOPE=global` env var (restore the pre-default-project behavior across all calls). See [Projects](../projects/) for the full model.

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

These providers need network access from the command running shmem. Inside a Codex command sandbox that marks its network as off (`CODEX_SANDBOX_NETWORK_DISABLED=1`), shmem still tries the agent, since an allowlisted sandbox can reach it; if the call fails the way a cut-off network does, `shmem ask` says so. Run the question from a regular terminal outside that session, or add an API key to `~/.shmem/.env` and run `shmem install --provider openai` (or `anthropic`, `gemini`, `openrouter`) in an environment with network access. An API key does not bypass sandbox network restrictions. Installation warns that answers may fail when it selects or keeps an agent-CLI provider in that sandbox.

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

Signing in connects this machine to your shmem account. Memory stays on the machine, where it's still what answers; the account keeps a private copy, and every machine signed in to it stays in sync. With no LLM on the machine, `shmem ask` answers through the server's QA.

### Sign in

```bash
shmem login
```

```
Opening your browser to sign in to shmem.secondmoment.ai.
If it didn't open: https://shmem.secondmoment.ai/auth/…
No account yet? shmem.secondmoment.ai is invite-only
for now. Request access: https://secondmoment.ai/shmem

Waiting for you to finish in the browser…

  ✓ signed in as you@example.com
  ✓ uploaded 9,412 memories from this machine
    (Mar 3 – today)
  · no other machines on this account yet

Your memory now lives in your account as well
as on this laptop. It's private to you, and it
stays in sync from here on.

On another machine: install shmem, then shmem login.
In the Claude app: add the connector
  https://shmem.secondmoment.ai/mcp
```

The lines about access and the Claude app come from the server, so a self-hosted server shows its own (or none). Check where you stand any time with `shmem status`:

```
Account:  you@example.com on shmem.secondmoment.ai
          synced 2 min ago · 2 machines
```

Running `shmem login` again while signed in just says so; `shmem login --switch-account` signs in as someone else.

Agents sign in the same way, through the `login` tool on shmem's local MCP server: ask yours to *"sign me in to shmem"*, and it relays the link and waits for you to finish.

### A new machine

Install shmem, then sign in with the same email:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | sh
shmem login
```

```
  ✓ signed in as you@example.com
  ✓ caught up on the last 30 days: 2,140 memories
    from your-laptop
  · older memories are downloading in the
    background. shmem status shows when it's done

Ready: shmem ask "what was I working on last week?"
```

The last 30 days arrive first, so `shmem ask` works within seconds; the rest of the account's history then downloads in the background, and `shmem status` shows `older memories: downloading` until it finishes. Or tell the new machine's agent: *"set up shmem, I already use it on my laptop"*.

### Signing in over SSH, or with no browser

Over SSH (or with `--no-browser`, or on Linux with no display), shmem doesn't open a browser. It prints a link to open on any computer; after you sign in there, the page shows a sign-in code with a Copy button. Paste it back into the terminal:

```
$ shmem login
(SSH session detected, so no browser is opened)

Open this link in a browser on any computer:
  https://shmem.secondmoment.ai/auth/…

Then paste the sign-in code it shows you.

Code: SHM-7Q4K-PX2N-…

  ✓ signed in as you@example.com
```

The code works only on the machine that started the sign-in, once, for 10 minutes. An agent asks you for the code and passes it to the `login` tool.

A server without that page (an older or minimal self-hosted one) falls back to pasting the address: after signing in, the browser lands on a `127.0.0.1` page that won't load. That's expected; copy the full address from the address bar and paste it into the terminal. Or forward the port and let the loopback finish on its own: pick one with `--port`, and forward it from your laptop when you connect:

```bash
ssh -L 53412:127.0.0.1:53412 devbox      # on your laptop
shmem login --no-browser --port 53412    # on devbox; open the link on your laptop
```

### Other servers

`shmem login` signs in to the server this machine already syncs with; on a machine that has never signed in, it uses `SHMEM_LOGIN_SERVER` if set (for installers that point a company's machines at its own server), and the hosted server otherwise. `--remote` picks any other:

```bash
shmem login --remote https://memory.example.com
```

Moving a machine that already syncs with one server to another asks first, since it uploads this machine's memory there; `--switch-server` answers yes. A server without sign-in needs a token from its operator: `shmem login --remote https://memory.example.com/mcp --token sk-...` (see [Reference](../reference/#shmem-login--shmem-logout)).

### Signing out, and deletes

`shmem logout` signs this machine out. Its memory stays here and keeps saving; it just stops syncing, and anything not yet uploaded uploads if you sign in again. If the server ends the session (it expired, or your access was removed), shmem says `signed out of <server>` and keeps answering from this machine until you run `shmem login` again.

Deleting a memory (`shmem delete`, or an agent's `delete_memory`) removes it from your account, and your other signed-in machines drop their copies on their next sync.

### Clients

Every machine with shmem installed uses local shmem, signed in with `shmem login`: capture hooks save every turn, and the agents' shmem MCP server is the local one. Surfaces without a local install reach the account directly:

| Client | How it reaches your account | Capture |
|--------|------------------------------|---------|
| Claude Code, Codex, Gemini CLI, OpenCode (shmem installed) | Local shmem, signed in with `shmem login` | Guaranteed (every message, by hooks) |
| Claude app (web, desktop, mobile), Cowork | The [shmem connector](../claude-app/) | Model-dependent: what the model saves |
| Claude Code without shmem installed | `claude mcp add --transport http shmem https://shmem.secondmoment.ai/mcp` (OAuth) | Model-dependent |
| ChatGPT | Developer Mode → add an MCP server with the URL | Model-dependent |

On a machine where shmem is installed and signed in, a claude.ai shmem connector is turned off in Claude Code automatically, since local shmem covers the same account. See [The Claude app](../claude-app/#on-a-computer-with-shmem-installed).

Without hooks, capture relies on the model saving what matters. The hosted server's instructions ask it to; for a client that ignores server instructions, add something like this to its system prompt:

```
When the user shares important decisions, preferences, or context that would be
useful in future conversations, use add_memory — one self-contained fact per
call, never several packed into one paragraph. Use ask_memory at the start of
conversations to check for relevant context.
```

---

## Team setup (self-hosted)

For teams that want to run their own shmem server. Each developer signs in to it, and the server stamps every memory with the authenticated caller. With an identity provider configured (`SHMEM_OAUTH_ISSUER`, see [Reference](../reference/)), developers sign in with `shmem login --remote`, like the hosted server; without one, the operator issues each developer a token from `keys.json`.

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

### 2. Create API keys (servers without sign-in)

With an identity provider configured, skip this step. Otherwise, `keys.json` in the server's root (`~/.shmem`, or `$SHMEM_ROOT`):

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

### 3. Sign in each developer's machine

Each developer installs shmem and signs in to the shared server:

```bash
shmem login --remote https://shmem.example.com/mcp                     # with sign-in
shmem login --remote https://shmem.example.com/mcp --token sk-alice-abc123   # with a keys.json token
```

Hooks still run locally, and what they save syncs to the server. Each developer's conversations are stamped with their identity. To point every machine at the server without typing `--remote`, set `SHMEM_LOGIN_SERVER` in the environment your installer provides.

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
