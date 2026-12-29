# Team setup (self-hosted)

For teams that want to run their own shmem server. Each developer signs in to it, and the server stamps every memory with the authenticated caller. With an identity provider configured (`SHMEM_OAUTH_ISSUER`, see [Transports](../transports/)), developers sign in with `shmem login --remote`, like the hosted server; without one, the operator issues each developer a token from `keys.json`.

Before exposing it to your network, read the [security checklist for running a server](https://github.com/second-moment-ai/shmem/blob/main/SECURITY.md#running-a-server): `streamable-http` only, TLS in front, never without auth.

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

With sign-in configured, add `SHMEM_AUTH_ANSWERS=1` to have this server answer everyone's questions, so developers need no API keys of their own. Without it, the server answers only for machines that have no LLM.

## 2. Create API keys (servers without sign-in)

With an identity provider configured, skip this step. Otherwise, issue each developer a key with `shmem-mcp keys create`, run on the server as the server's user (with the same `SHMEM_ROOT`, if you set one). It prints the token once; send it to the developer and don't keep a copy:

```bash
shmem-mcp keys create alice@macbook --agent claude-code --data-root /data/shmem/users/alice --label "alice laptop"
shmem-mcp keys create alice@macbook --agent antigravity --data-root /data/shmem/users/alice
shmem-mcp keys create bob@workstation --agent claude-code --data-root /data/shmem/users/bob --expires 90d
```

The keys go into `keys.json` in the server's root (`~/.shmem`, or `$SHMEM_ROOT`), which stores only a SHA-256 hash of each token. A server that found `keys.json` when it started picks up changes within a few seconds. One started before the file existed, as in step 1, is not checking keys at all: restart it after creating the first key (`keys create` says so when it creates the file). `shmem-mcp keys list` shows them (never the tokens), `shmem-mcp keys rotate <id>` issues a replacement and retires the old one (`--grace 24h` keeps the old one working while clients move over), and `shmem-mcp keys revoke <id>` stops one at once. See [Transports](../transports/#api-keys) for the file format and for migrating a `keys.json` written by hand.

Each key maps to a user identity. The server extracts identity from the auth token — callers cannot impersonate each other. Same user can have multiple tokens (one per client), all pointing to the same root. Different users get fully isolated databases.

## 3. Sign in each developer's machine

Each developer installs shmem and signs in to the shared server:

```bash
shmem login --remote https://shmem.example.com/mcp                     # with sign-in
shmem login --remote https://shmem.example.com/mcp --token -   # with a key from `shmem-mcp keys create`, pasted on stdin
```

Hooks still run locally, and what they save syncs to the server. Each developer's conversations are stamped with their identity. To point every machine at the server without typing `--remote`, set `SHMEM_LOGIN_SERVER` in the environment your installer provides.

## 4. Query across the team

```bash
shmem ask "Has anyone dealt with the Stripe webhook race condition?"
```

Or filter to a specific person:

```
recall_memory(query="auth architecture", caller_user="alice@macbook")
```
