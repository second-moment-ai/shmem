# Hosted setup

Connect to a remote shmem server — no local API key needed. The host provides QA synthesis, and your memory is shared across all your AI clients (Claude Code, Antigravity, Claude Desktop, ChatGPT).

## Quickstart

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

## How it works

A hosted `shmem-mcp` server runs on a remote machine. Each user authenticates with a bearer token, which maps to an isolated database. The host provides QA synthesis (typically Claude Sonnet or Haiku) — users don't need their own API keys.

```
Your machine                          Server
┌──────────────┐                    ┌───────────────────┐
│ Claude Code  │──── Bearer ────────│                   │
│ Antigravity  │──── Token  ────────│   shmem-mcp       │
│ Claude Desk  │──── Auth   ────────│   (streamable-http│
│ ChatGPT      │────────────────────│    + keys.json)   │
└──────────────┘                    └───────────────────┘
```

## Per-client setup

If you prefer to configure things by hand, or are using a client other than Claude Code:

### Claude Code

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

### Antigravity

`~/.gemini/config/mcp_config.json` (Antigravity's remote servers must use streamable HTTP):

```json
{
  "mcpServers": {
    "shmem": {
      "serverUrl": "https://shmem.example.com/mcp",
      "headers": { "Authorization": "Bearer sk-your-token" }
    }
  }
}
```

`~/.gemini/config/hooks.json` captures each turn:

```json
{
  "shmem": {
    "Stop": [{ "type": "command", "command": "shmem hook antigravity-stop", "timeout": 10 }]
  }
}
```

### Claude Desktop

Supports remote MCP servers natively via streamable-http. Go to **Settings → Connectors** and add a remote MCP server with your server URL and bearer token. (Remote servers must be added through the Settings UI, not `claude_desktop_config.json`.)

Claude Desktop has no hooks, so capture relies on the model following a system-prompt instruction:

```
When the user shares important decisions, preferences, or context that would be
useful in future conversations, use add_memory — one self-contained fact per
call, never several packed into one paragraph. Use ask_memory at the start of
conversations to check for relevant context.
```

### ChatGPT

Supports MCP servers in Developer Mode (Pro, Plus, Team plans). Settings → Developer Mode → add an MCP server with the remote URL and bearer token. Like Claude Desktop: no hooks, capture relies on the model.

## Client comparison

| Client | MCP transport | Hooks | Capture |
|--------|---------------|-------|---------|
| Claude Code | streamable-http | UserPromptSubmit + Stop | Guaranteed (every message) |
| Antigravity | streamable-http | Stop (reads the transcript) | Guaranteed (every turn) |
| Claude Desktop | streamable-http (via Connectors) | None | Model-dependent (prompt) |
| ChatGPT | streamable-http | None | Model-dependent (prompt) |
