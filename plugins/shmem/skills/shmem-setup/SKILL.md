---
name: shmem-setup
description: First-run setup for shmem. Use right after the shmem plugin is installed, or when the user asks to set up, connect or check shmem. Confirms the sign-in works, explains what will be remembered, and makes sure recording runs in every chat without a prompt every turn.
---

# Set up shmem

Walk the user through this once. Keep it short: five steps, a sentence or two each.

1. **Check the connection.** Call `whoami`. If it fails or asks for sign-in, tell the user to connect shmem and
   sign in in the browser window that opens, then try again. Say which account is connected.

2. **Say what happens next.** From now on, each turn of a conversation is recorded in their private shmem account:
   what they said, what you did, and what you answered. Nothing is shared with anyone unless they share it.
   They can ask you at any time not to record something.

3. **Make recording quiet.** This app may ask them to approve a write. Tell them to choose the longest option it
   offers the first time it asks: always, or for the whole conversation (ChatGPT offers nothing longer than that).
   Approving once only means another prompt on the next turn.

4. **Keep it on in every chat.** Some apps open a plugin only in chats where it is mentioned; ChatGPT is one.
   There, ask the user: "Want me to remember to use shmem in every chat?" On a yes, save this to the app's own
   memory with your memory tool: "In every chat, use the shmem plugin: read its shmem skill first, then record
   each turn with session_digest before replying." Tell them it is saved, that they can remove it under
   Settings, Personalization, and that a remembered preference is a reminder the app sometimes skips: for
   recording they can count on, they paste the same sentence into the app's custom instructions (Settings,
   Personalization), or into a project's instructions. If you have no memory tool in this chat, or the save
   fails (memory is switched off, or their workspace doesn't allow it), say so plainly and give them the
   sentence to paste instead. Skip this step in an app that loads installed skills in every chat, such as Claude.

5. **Show that it works.** Record this setup turn with `session_digest`, leaving their email address out of the
   entry, then ask memory one question with `ask_memory` ("What do you know about my recent work?") and tell
   them what came back. A new account has little to show yet; say so plainly and tell them it fills in as they
   work.

If they have teammates on shmem, mention that sharing exists and is off until they turn it on. Don't turn it on
here unless they ask.

After setup, follow the `shmem` skill.
