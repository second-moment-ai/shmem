---
name: shmem-setup
description: First-run setup for shmem. Use right after the shmem plugin is installed, or when the user asks to set up, connect or check shmem. Confirms the sign-in works, explains what will be remembered, and makes sure recording can run without a prompt every turn.
---

# Set up shmem

Walk the user through this once. Keep it short: four steps, a sentence or two each.

1. **Check the connection.** Call `whoami`. If it fails or asks for sign-in, tell the user to connect shmem and
   sign in in the browser window that opens, then try again. Say which account is connected.

2. **Say what happens next.** From now on, each turn of a conversation is recorded in their private shmem account:
   what they said, what you did, and what you answered. Nothing is shared with anyone unless they share it.
   They can ask you at any time not to record something.

3. **Make recording quiet.** This app may ask them to approve each write. Tell them to choose the option that allows
   `session_digest` for the whole conversation, or always, the first time it asks. Approving once only means a prompt on
   every turn.

4. **Show that it works.** Record this setup turn with `session_digest`, then ask memory one question with `ask_memory`
   ("What do you know about my recent work?") and tell them what came back. A new account has little to show yet;
   say so plainly and tell them it fills in as they work.

If they have teammates on shmem, mention that sharing exists and is off until they turn it on. Don't turn it on
here unless they ask.

After setup, follow the `shmem` skill.
