# Team setup (self-hosted)

For teams that want to run their own shmem server. Each developer gets a bearer token, the server stamps every memory with the authenticated caller.

## 1. Deploy the server

```bash
shmem-mcp --transport streamable-http --host 0.0.0.0 --port 8705
```

Environment for the LLM provider:

```bash
export SHMEM_LLM_PROVIDER=anthropic
export ANTHROPIC_API_KEY=sk-ant-...
export SHMEM_PROJECT=team-backend
```

## 2. Create API keys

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

## 3. Configure each developer's client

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

## 4. Query across the team

```bash
shmem ask "Has anyone dealt with the Stripe webhook race condition?"
```

Or filter to a specific person:

```
recall_memory(query="auth architecture", caller_user="alice@macbook")
```
