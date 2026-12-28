# The Claude app

The Claude app (claude.ai on the web, Claude Desktop, and Claude on mobile) reaches your shmem memory through a **connector**. It signs in to the same shmem account your machines sign in to with `shmem login`, so it answers from the same memory, and what it saves reaches your machines.

The rule of thumb: a computer with shmem installed signs in with `shmem login`, and its agents use local shmem. Surfaces with no local install (the Claude app, Cowork) use the connector, whose sign-in is the login. Same account, same memory, no tokens to copy anywhere.

## Add the connector (one person)

1. In the Claude app, open **Settings → Connectors → Add custom connector**.
2. Name it `shmem`, and enter the URL:

   ```
   https://shmem.secondmoment.ai/mcp
   ```

3. Click **Connect**, sign in **with the same email you use for `shmem login`**, and allow access.

Then ask Claude something you've worked on, such as *"what did I decide about the billing retries?"*, and it answers from your shmem account.

Hosted shmem is invite-only for now; if you can't sign in, [request access](../signup/). A self-hosted server works the same way with its own URL (`https://<your server>/mcp`).

## Add it for your whole organization

On a Claude Team or Enterprise plan, an Owner adds the connector once, for everyone:

1. An Owner opens **Admin settings → Connectors** and adds a custom connector with the URL `https://shmem.secondmoment.ai/mcp`. **Keep "shmem" in the connector's name** (`shmem`, or something like `Acme shmem`): that's how shmem recognizes it on members' machines (see [below](#on-a-computer-with-shmem-installed)).
2. Each member finds it under **Settings → Connectors**, clicks **Connect**, and signs in with their own email. Every member reaches their own account; nobody sees anyone else's memory through the connector.

## Where the app's memory comes from

The Claude app has no capture hooks, so shmem doesn't see your conversations there. What it remembers from the app is what Claude saves through the connector: the server's instructions ask Claude to save the durable facts of a conversation (decisions, findings, preferences) at natural milestones, and you can always say *"remember this"*. Transcripts are not captured.

Most of your memory comes from your coding agents, which a local install captures in full. An account that's new to the app and has nothing from a computer yet says so:

```
This shmem account has no memory yet. Memory comes from your coding agents:
install shmem on your computer (https://shmem.secondmoment.ai/install) and
sign in with this same email.
```

Memory the app saves belongs to no project, so it's **account-wide**: on your machines, it shows up in every project's answers (`shmem ask`, `shmem query`, and the MCP tools), not only under `--project default`. Choosing a project from the app isn't supported yet.

## On a computer with shmem installed

Claude Code can see claude.ai connectors too, so a computer with both local shmem and the connector would offer two sets of shmem tools for the same account, and split writes across two paths. shmem avoids that on its own:

- **Signed in here: the connector is turned off in Claude Code.** When this machine is signed in with `shmem login`, shmem adds a permissions deny rule for the connector's tools (`mcp__claude_ai_shmem__*`, or the name your connector has) to `~/.claude/settings.json`. Claude Code then hides those tools, and every other connector keeps working. Local shmem already syncs with the account, so nothing is lost. `shmem login` and `shmem install` add the rule for a connector they find, the capture hook checks for a newly added connector at most once a day, and `shmem logout` removes the rule. `shmem status` shows it:

  ```
  Account: you@example.com on shmem.secondmoment.ai
           synced 2 min ago
           claude.ai shmem connector off here (this machine covers it)
  ```

- **Signed in here: the shmem plugin is turned off in Claude Code too.** A shmem plugin installed in the Claude app, by you or by your organization, syncs into Claude Code with its own server for the same account and a skill written for an app with no local shmem. When shmem finds it among the plugins Claude Code has synced, it sets `"shmem@synced": false` under `enabledPlugins` in `~/.claude/settings.json`, so that neither loads, and adds a deny rule for the server's tools (`mcp__plugin_shmem_shmem__*`), which still holds for a plugin your organization requires. The skill `shmem install` writes to `~/.claude/skills/shmem` is the one Claude then reads. An `enabledPlugins` entry for the plugin that you wrote is left as it is, and so is shmem's own once you change or remove it; to keep the plugin's tools as well, remove the deny rule, and it stays removed. `shmem logout` removes the rule and the entry shmem wrote. `shmem status` reads `claude.ai shmem plugin off here (this machine covers it)`, or `claude.ai shmem connector and plugin off here (this machine covers them)` when both are off.

- **Not signed in here: the connector stays on, and shmem asks you to sign in.** The connector is then the only way this machine's agents reach your account, and memory saved on this machine isn't reaching it. `shmem install` offers to sign in right away, `shmem status` reads `Account: not signed in · you have an account (Claude app)`, and commands and agent answers end with a one-line reminder until you run `shmem login`. Signing in is usually one click, since your browser already holds the session from connecting the app. Nothing saved before then is lost: that first sign-in asks which of this machine's projects sync.

The server's instructions say the same to the model: the local server names itself the one to use, and the connector defers to a local shmem server when one is connected.

## Claude Code without a local install

On a machine where you won't install shmem, Claude Code can reach the hosted server directly over OAuth:

```bash
claude mcp add --transport http shmem https://shmem.secondmoment.ai/mcp
```

Claude Code opens the sign-in the first time it uses the server. This works, but it isn't the recommended path: without a local install there is no automatic capture, so memory comes only from what the model saves. With shmem installed, use `shmem login` instead.
