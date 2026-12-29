# Plugins

A shmem plugin is the one-step way to give an assistant your memory where shmem can't be installed: the Claude apps, ChatGPT, and other hosted assistants. It bundles two things:

- the **connection** to your shmem account (`https://shmem.secondmoment.ai/mcp`, signed in through your browser), and
- a **skill** that teaches the assistant to record each turn as you work, look things up before answering, and share with your team only when you say so.

The same folder, [`plugins/shmem`](https://github.com/second-moment-ai/shmem/tree/main/plugins/shmem), is packaged for each assistant that installs plugins.

On a computer with shmem installed you don't need a plugin. `shmem install` already captures every session there, and it [turns a synced shmem plugin off](../claude-app/#on-a-computer-with-shmem-installed) in Claude Code so the two don't double up.

## Install

| Assistant | Install |
|-----------|---------|
| Claude (web, desktop, mobile) | **Customize → Plugins → Add → Add marketplace**, enter `second-moment-ai/shmem`, then install **shmem**. On a Team or Enterprise plan an Owner can add it for everyone. |
| Claude Code without shmem installed | `claude plugin marketplace add second-moment-ai/shmem`, then `claude plugin install shmem@shmem` |
| ChatGPT | Download the `plugins/shmem` folder as a zip and upload it under **Plugins**, or have a workspace admin add it for everyone |
| Codex without shmem installed | `codex plugin marketplace add second-moment-ai/shmem` |
| Antigravity, Gemini CLI | Copy the `plugins/shmem` folder and install it from disk: `agy plugin install <folder>` or `gemini extensions install <folder>` |

The first time the assistant uses shmem it asks you to connect: sign in with the email of your shmem account. Hosted shmem is invite-only for now; if you can't sign in, [request access](../signup/). A self-hosted server needs its own URL in the plugin's connection files.

An assistant with no plugin support can still [add the server by its URL](../hosted-setup/#clients). It gets the tools, without the skill.

## What gets remembered

A hosted assistant has no capture hooks, so the assistant keeps the record itself with the `session_digest` tool: one entry each turn, holding what you said, what it did (a line per tool call or step), and what it answered. Entries go to your own account and are private unless you share them.

Capture here depends on the model doing it, so it is good but not guaranteed. Three things help:

- **Let it record without asking each time.** An app that confirms tool calls asks you to approve the first `session_digest`. Choose the option that allows it for the conversation, or always.
- **Keep the skill enabled.** Assistants follow a skill you installed more readily than instructions that arrive from a server.
- **In ChatGPT, bring shmem into the chat.** ChatGPT opens a plugin only in chats where it is mentioned. Type `@shmem` in your first message, or make it standing: add a line to your custom instructions (**Settings → Personalization**), or to a project's instructions, so every chat uses it: "In every chat, use the shmem plugin: read its shmem skill first, then record each turn with session_digest before you reply." The setup skill offers to save this to ChatGPT's memory for you; a remembered preference is skipped more often than an instruction, so paste the line if chats go unrecorded. ChatGPT may ask you to approve a write, most often when the turn has a name, an address or a figure in it; choose **Allow for this conversation**.

Ask it not to record something and it won't.

## Reading and sharing

The skill has the assistant check memory before it answers when you refer to earlier work ("where were we", "what did we decide about…"), and answer from what your other tools captured as well as what this app recorded. [Sharing](../sharing/) is off until you turn it on, and nothing is shared without your yes.
