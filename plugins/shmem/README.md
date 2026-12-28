# shmem plugin

One folder, packaged for each assistant that can install a plugin. It connects the hosted shmem server
(`https://shmem.secondmoment.ai/mcp`, sign-in in the browser) and adds a skill that teaches the assistant to keep
your memory complete, look things up before answering, and share with your team only when you say so.

Use it where shmem can't be installed: the Claude apps, ChatGPT, and other hosted assistants. On a computer with
the shmem CLI installed you don't need it. `shmem install` already captures every session there, and it turns this
plugin's tools off in Claude Code so the two don't double up.

| Assistant | What it reads here | Install |
| --- | --- | --- |
| Claude (apps and Claude Code) | `.claude-plugin/plugin.json`, `.mcp.json`, `skills/` | Add the marketplace `second-moment-ai/shmem`, then install `shmem`. In Claude Code: `claude plugin marketplace add second-moment-ai/shmem && claude plugin install shmem@shmem` |
| ChatGPT and Codex | `plugin.json`, `mcp.json`, `skills/` | `codex plugin marketplace add second-moment-ai/shmem`, or upload this folder as a zip in ChatGPT |
| Antigravity | `.antigravity-plugin/plugin.json`, `mcp_config.json`, `rules/AGENTS.md`, `skills/` | `agy plugin install <this folder>` |
| Gemini CLI | `gemini-extension.json`, `GEMINI.md`, `skills/` | `gemini extensions install <this folder>` |

After installing, connect and sign in once when the assistant asks. Your memories are private to your account
unless you share them. [Privacy policy](https://shmem.secondmoment.ai/privacy/) ·
[Docs](https://shmem.secondmoment.ai/docs/)

## What's in the skill

- **Capture.** Hosted assistants have no automatic capture, so the skill has the assistant record each turn as you
  work, with `session_digest`: what you said, what it did, what it answered.
- **Recall.** `ask_memory` for a cited answer about past work, `recall_memory` for the raw dated facts.
- **Sharing.** Off until you turn it on, and nothing is shared without your yes.

`skills/shmem-setup` is a first-run walkthrough (ChatGPT runs it after install). `rules/AGENTS.md` and `GEMINI.md`
are the same short always-on note, for the assistants that load one.
