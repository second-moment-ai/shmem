# Hosted shmem

Hosted shmem is a shmem **account** on a server we operate. It's the same memory you run locally, kept in your account as well as on your machine, so it can follow you. You've probably already [installed shmem locally](../get-started/), and that's the right place to start: a local install sets up capture and imports your history, so your agent remembers your work immediately.

Sign in when local isn't enough, specifically when you want to:

1. **Use one memory across machines.** Laptop, desktop, a cloud dev box: sign each one in, and they all stay in sync with your account.
2. **Use it in the Claude app.** The [shmem connector](../claude-app/) answers from the same account on claude.ai, Claude Desktop and mobile.
3. **Share memory with your team.** Share a project, and teammates' agents draw on the context your sessions captured, and vice versa.
4. **Skip the API key.** The server answers your questions with its own LLM, and we cover the cost for now.

If none of those apply yet, stay local: there's no benefit to an account until you hit one of them.

[**Request access →**](../signup/)

## Sign in

On a machine without shmem, this installs it and signs you in:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_LOGIN=1 sh
```

On a machine with shmem installed:

```bash
shmem login
```

It opens your browser to sign in, then asks which of this machine's projects sync with your account: all, none, or the ones you pick. The others stay on this machine only. On another machine, do the same with the same email, and it catches up on what your other machines saved. Your agent can do it for you: tell it *"set up shmem, I already use it on my laptop"*. [Signing in](../hosted-setup/) has the details: new machines, signing in over SSH, other servers, and signing out.

In the Claude app, add the connector `https://shmem.secondmoment.ai/mcp` and sign in with the same email. See [The Claude app](../claude-app/).

## What changes when you sign in

| | Local (start here) | Signed in |
|---|---|---|
| Setup | One-line install (runs `shmem install`) | `shmem login` on each machine; the connector in the Claude app |
| Where memory lives | Your machine (`~/.shmem`) | Your machine, plus your account on our server, isolated per user |
| Other machines | — | Stay in sync with the account, full history included |
| LLM for answers | Yours: an API key, a signed-in Claude Code or Codex, or a local model | Ours, and we cover the cost for now. No API key needed; [your own](../hosted-setup/#who-answers-your-questions) if you prefer |
| Capture | Local hooks on your machine | The same hooks; what they save syncs |
| Team sharing | — | Yes, per project ([Sharing](../sharing/)) |

### Claude.ai and Cowork

Add shmem as a custom connector with the URL `https://shmem.secondmoment.ai/mcp`, and sign in when asked.

There are no hooks here, so the agent records your session itself with `session_digest`, usually once in each turn that settles a decision. Cowork asks you to approve each call. Choose **Allow for this task** on the first prompt so the rest of the session records without asking again; **Allow once** brings the prompt back on every call.

## What we store, and where

- **What:** the memories your machines upload and what the Claude app saves through the connector, plus the retrieval structures shmem builds over them.
- **Where:** on our server, in a database **isolated per account**. Your memories are not visible to other users unless you share a project with them.
- **LLM synthesis:** answers run on our server, on our own key, and we cover the cost: for the connector's `ask_memory`, and for `shmem ask` and your agents on a signed-in machine, unless you chose an LLM of your own there. The memories a question needs are sent to the model to write the answer.
- **Training our models:** the [Hosted Terms](../hosted-terms/#ai-training-opt-out), which you agree to on the [signup form](https://shmem.secondmoment.ai/signup/), let us use the memory in your account to train and improve our own models. This is on unless you opt out, which you can do at any time by emailing [hello@secondmoment.ai](mailto:hello@secondmoment.ai). An opt-out applies from then on.

To keep something out of memory, set `SHMEM_INCOGNITO=1` for that session, or exclude it with a [`.shmemignore`](../reference/) rule.

## Team sharing

Sharing is per project and revocable: create a group, invite teammates by email, and share specific projects with the group. A project you haven't shared stays private to you. Your agent can do all of this through shmem's sharing tools, or you can use the `shmem group` and `shmem share` commands. See [Sharing](../sharing/).

## Managing and deleting your data

- **Delete memories** with `shmem delete` (or your agent's `delete_memory` tool). A delete leaves your account and reaches your other signed-in machines on their next sync.
- **Sign a machine out** with `shmem logout`. Its memory stays on that machine and stops syncing.
- **Delete everything:** ask, and we delete your account and all of its memory.

## Pricing

While the service is in its early period, access is approved manually and we cover the LLM cost of answering your questions: you don't need an API key, and there's no per-user usage limit today. As it matures we'll introduce clearer plans; existing users will hear about any change well ahead of time.

## Running it yourself

You can run the multi-user server on your own infrastructure. There's no license key and no separate build — team sharing, groups and project grants are in the same binary you already have, and self-hosting needs nothing from us. Machines sign in to it with `shmem login --remote https://<your server>/mcp`.

What this hosted service sells is the operating, not the software: we run the server, keep it up, and cover the LLM synthesis cost. If you'd rather not do that yourself, email [hello@secondmoment.ai](mailto:hello@secondmoment.ai).

## Questions

Email [hello@secondmoment.ai](mailto:hello@secondmoment.ai) — for access, larger-team needs, or anything unclear above.
