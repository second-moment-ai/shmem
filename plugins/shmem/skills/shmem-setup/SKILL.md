---
name: shmem-setup
description: First-run setup for shmem. Use right after the shmem plugin is installed, or when the user asks to set up, connect or check shmem. Confirms the sign-in works, explains what will be remembered, and sets up recording for the app it is running in: Claude, ChatGPT, or a coding tool.
---

# Set up shmem

Walk the user through this once. Keep it short: a sentence or two per step.

## 1. Check the connection

Call `whoami`. If it fails or asks for sign-in, tell the user to connect shmem and sign in in the browser window
that opens, then try again. Say which account is connected.

## 2. Say what happens next

From now on, each turn of a conversation is recorded in their private shmem account: what they said, what you
did, and what you answered. Nothing is shared with anyone unless they share it. They can ask you at any time not
to record something.

## 3. Set up recording for this app

Do the one section below that matches the app you are running in, and skip the others.

### Claude (claude.ai, the Claude desktop and mobile apps)

- Nothing to switch on. Claude lists this plugin's skills in every chat.
- The first time you record, Claude asks the user to approve the tool. Tell them to choose **Always allow**, so
  they are not asked again every turn.

### ChatGPT (web, desktop and mobile)

- ChatGPT uses a plugin only in chats where it is mentioned. To keep shmem on in every chat, give the user this
  line in a block they can copy, and tell them to paste it once into **Settings, Personalization, Custom
  instructions**:

  ```
  In every chat, use the shmem plugin: read its shmem skill first, then record each turn with session_digest before replying.
  ```

- Tell them that without the line they can still type `@shmem` at the start of a chat to bring it in.
- ChatGPT may ask them to approve an entry, most often when the turn has a name, an address or a figure in it.
  Tell them to choose **Allow for this conversation**. ChatGPT offers nothing longer.

### A coding tool (Claude Code, Codex, Antigravity, Cursor, VS Code)

First find out whether shmem is installed on this computer. It is if a second shmem server is connected besides
this plugin's (in Claude Code its tools are named `mcp__shmem__…`), or if `shmem --version` runs in the terminal.

- **shmem is installed.** It already saves every prompt, tool call and reply here by itself. Tell the user that,
  don't record with `session_digest`, and use the local server's tools to read memory. Running `shmem install`
  again sets this tool up if it was added after shmem was.
- **shmem is not installed** (this includes a coding session that runs in the cloud). Nothing is saved here
  unless you record it, so record each turn as the `shmem` skill says. When the tool asks the user to approve the
  first entry, tell them to allow it always. In Claude Code, Codex and Antigravity, mention once that
  installing shmem on the computer (https://shmem.secondmoment.ai/install) captures every turn by itself, with
  nothing left to the model. Cursor and VS Code have no such capture, so there this plugin is how their work is
  remembered.
- **Codex without shmem installed** is like ChatGPT: it uses a plugin only in sessions where it is mentioned.
  Offer to add this line to `~/.codex/AGENTS.md`, which Codex reads in every session, and add it once the user
  agrees:

  ```
  In every session, use the shmem plugin: read its shmem skill first, then record each turn with session_digest before replying.
  ```

### Any other app

Record each turn as the `shmem` skill says. If the app asks the user to approve an entry, tell them to choose
the longest option it offers.

## 4. Show that it works

Unless shmem is installed on this computer, record this setup turn with `session_digest`, leaving their email
address out of the entry. Then ask memory one question with `ask_memory` ("What do you know about my recent
work?") and tell them what came back. A new account has little to show yet; say so plainly and tell them it
fills in as they work.

If they have teammates on shmem, mention that sharing exists and is off until they turn it on. Don't turn it on
here unless they ask.

After setup, follow the `shmem` skill.
