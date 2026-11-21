# Hosted shmem

Hosted shmem is the same memory you run locally, but on a server we operate. You've probably already [installed shmem locally](../get-started/) — that's the right place to start, because a local install sets up capture and imports your history so your agent remembers your work immediately.

Move to hosted when local isn't enough — specifically, when you want to:

1. **Share memory with your team.** Teammates' agents draw on the same context, so the knowledge one person's sessions capture is available to everyone's.
2. **Use one memory across machines.** Laptop, desktop, a cloud dev box — all reading and writing the same memory instead of a separate silo per device.
3. **Run where you can't install a binary.** Sandboxed agents, hosted IDEs, CI jobs — anywhere the local binary isn't an option, a hosted MCP URL still works.

If none of those apply yet, stay local — there's no benefit to hosting until you hit one of them.

[**Request access →**](../signup/)

## What changes when you go hosted

| | Local (start here) | Hosted (the upgrade) |
|---|---|---|
| Setup | One-line install (runs `shmem install`) | Paste one MCP URL — no binary |
| Where memory lives | Your machine (`~/.shmem`) | Our server, isolated per user |
| LLM API key | Yours | Ours — we cover the synthesis cost |
| Capture | Local hooks on your machine | Your agent writes through the MCP URL |
| Team sharing | — | Yes, via the web console |

The one-time setup, once your access is approved:

```bash
claude mcp add --transport http shmem \
  https://shmem.secondmoment.ai/mcp \
  --header "Authorization: Bearer <your-token>"
```

That's the whole thing — no binary, no config file, no API key of your own. Then ask your agent *"do you remember what we worked on yesterday?"* and it answers from your stored history. Any MCP-capable agent works; for non–Claude Code clients, point the HTTP MCP config at the same URL and `Authorization` header.

### Claude.ai and Cowork

Add shmem as a custom connector with the URL `https://shmem.secondmoment.ai/mcp`, and sign in when asked.

There are no hooks here, so the agent records your session itself with `session_digest`, usually once in each turn that settles a decision. Cowork asks you to approve each call. Choose **Allow for this task** on the first prompt so the rest of the session records without asking again; **Allow once** brings the prompt back on every call.

## What we store, and where

- **What:** the conversation turns your agent captures (the same facts you'd store locally), plus the retrieval structures shmem builds over them.
- **Where:** on our server, in a database **isolated per user** and keyed to your bearer token. Your memories are not visible to other users.
- **LLM synthesis:** when your agent calls `ask_memory`, we run the synthesis on our own key and cover the cost. Your stored facts are sent to the model to generate the answer and used for nothing else.

To keep something out of memory, set `SHMEM_INCOGNITO=1` for that session, or exclude it with a [`.shmemignore`](../reference/) rule.

## Team sharing

The hosted web console lets you create a group, invite teammates by email, and share specific projects with the group. Sharing is per-project and revocable — a project you haven't shared stays private to you. Once shared, a teammate's agent can answer from context your sessions captured, and vice versa.

## Managing and deleting your data

- **Browse and prune** your memories from the console — delete individual facts or bulk-prune by date range or project.
- **Delete everything:** ask and we'll remove your database entirely.

## Pricing

While the service is in its early period, access is approved manually and we cover the LLM synthesis cost — there's no per-user usage limit today. As it matures we'll introduce clearer plans; existing users will hear about any change well ahead of time.

## Running it yourself

You can run the multi-user server on your own infrastructure. There's no license key and no separate build — team sharing, groups and project grants are in the same binary you already have, and self-hosting needs nothing from us.

What this hosted service sells is the operating, not the software: we run the server, keep it up, and cover the LLM synthesis cost. If you'd rather not do that yourself, email [hello@secondmoment.ai](mailto:hello@secondmoment.ai).

## Questions

Email [hello@secondmoment.ai](mailto:hello@secondmoment.ai) — for access, larger-team needs, or anything unclear above.
