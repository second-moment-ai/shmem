# Things to try

Real workflows that show how shmem changes the way you work with AI agents.

## Pick up where you left off

You closed your laptop Friday afternoon. Monday morning, new session:

```
You: What was I working on Friday?
```

shmem retrieves your last conversation, and your agent responds with the exact context — what you were debugging, what approach you'd decided on, what was left to do.

## Remember decisions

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

## Multi-agent continuity

You use Claude Code for backend work and Cursor for frontend. You build an API endpoint in Claude Code, then in Cursor:

```
You (Cursor): What's the API contract for the users endpoint?
```

shmem serves the same memory to both agents. Cursor knows about the pagination params, response format, and rate limits without you repeating anything.

## Debug history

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

## Coding preferences

Tell your agent, once:

```
You: I prefer explicit error handling over try/catch blocks.
     Always use named returns in Go.
     Never use console.log — use the structured logger.
```

Every future session, shmem surfaces these preferences when relevant. Your agent writes code the way you like it from the start.

## Team context sharing (hosted / team mode)

Your teammate debugged a payment processing race condition last week. You hit a similar issue today:

```
You: Has anyone on the team dealt with Stripe webhook race conditions?
```

shmem searches across team members' conversations and surfaces your teammate's debugging session — the root cause, the fix, and why they rejected the obvious solution.
