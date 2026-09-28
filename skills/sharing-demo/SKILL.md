---
name: sharing-demo
description: Set up and run the shmem sharing demo — two local personas, a multi-tenant server, the memberships sharing model, share rules, nominations, and the audit ledger. Use when someone wants to see, evaluate, or develop the sharing stack.
license: Apache-2.0
metadata:
  author: second-moment-ai
  version: "2.0"
---

# shmem sharing demo

This skill runs a self-contained demo of the sharing stack (the
memberships model). It provisions two personas — **dan** (author) and
**taylor** (teammate) — each with their own shmem root, talking to a
local multi-tenant `shmem-mcp` server over bearer-token HTTP. Nothing
touches the operator's real `~/.shmem` data or any hosted server.

## What the stack demonstrates

| Feature | Surface |
|---|---|
| Projects as SETS of facts; a share moves a membership (one id everywhere, no copies) | `shmem share <fact-id|n-id>` |
| Nominations with never-rules (global = content policy; per-project = target-scoped) | `share-rules.yml` (`rules:` / `never:` / `projects:`) |
| Redaction mints facts (filter hits ship a cleaned new fact) | `.shmemignore` + `shmem share <id>` |
| Live visibility, computed from memberships + grants | `shmem share show <fact-id>` |
| Amend = retract-and-replace (no supersedes machinery) | `shmem share --amend <id>` |
| Span unshare (any member id; --only / --from / --everywhere) | `shmem unshare <id>` |
| Content-free events; the log joins to live facts — "(retracted)" | `shmem share log [--all]` |
| Grants as the audience (two bits: r / rw); the grant IS the standing share | `shmem project share <p> -g <group> -p rw` |
| Co-writable spaces, loud first-writer-wins conflicts, refcounted foreign facts | `shmem share … --to owner/project` |
| Auto-pull of granted projects (membership-time sweep cursors) | any read (`ask`/`query`) sweeps them in |
| Agent tools — the whole loop is MCP-native (no shell needed) | `scan_shares`, `distill_facts`, `share_facts`, `share_status`, `share_log`, `share_show`, `unshare_facts`, `discard_nomination` |
| Web surface for status + logs | `shmem dashboard` → Sharing page |

## Prerequisites

- Go toolchain (builds `shmem`/`shmem-mcp` from this repo).
- A generation-capable LLM config in `~/.shmem/.env` (e.g.
  `ANTHROPIC_API_KEY` + `SHMEM_QA_PROVIDER=anthropic`). Setup copies the
  relevant lines into the sandbox roots. Without one, scan/distill
  steps fail with a clear error; span shares, memberships, grants, and
  cross-user pull acts still work.
- `sqlite3` and `curl` on PATH (macOS/Linux defaults are fine).

## Running the demo

1. `skills/sharing-demo/setup.sh` — builds binaries, starts the server
   (port 8707, override with `SHMEM_DEMO_PORT`), creates the sandbox at
   `~/.shmem-sharing-demo` (override with `SHMEM_DEMO_DIR`), creates
   group `dan/demo-team`, seeds dan's corpus.
2. Follow `WALKTHROUGH.md` next to this file — twelve acts, each a few
   commands with the expected observation stated. Run the acts in order
   (later acts assume earlier state). The scripted version is
   `demo-play.sh` (`FAST=1` for a headless dry-run).
3. `skills/sharing-demo/teardown.sh` — stops the server, removes the
   sandbox.

When driving this demo for a person, prefer running the commands
yourself and showing the interesting output over dumping the whole
walkthrough at once. The "What to react to" section at the bottom of
WALKTHROUGH.md lists the product questions the stack exists to answer —
end the demo by asking those.

## Troubleshooting

- **Server didn't start**: `cat ~/.shmem-sharing-demo/server.log`. Port
  in use → `SHMEM_DEMO_PORT=8717 setup.sh`.
- **"QA LLM unavailable" / distill errors**: no provider config made it
  into the sandbox; put one in `~/.shmem-sharing-demo/dan-root/.env`
  (and taylor's) then re-run the failing command.
- **`permission denied` on a pull or share that should work**: check
  taylor accepted the invite (`as-taylor admin group list`) and that
  the grant exists (`as-dan project info <name>` shows the grants).
- **Stale sandbox**: `teardown.sh` then `setup.sh` — the demo is
  disposable by design.
