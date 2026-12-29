# Request hosted access

> **New to shmem? [Start local first.](../get-started/)** A local install sets up capture and imports your existing history, so your agent remembers your work right away — that's the fastest way to see what shmem does. Sign in to an account once you want your memory on other machines, in the Claude app, or shared with a team. ([Why?](../hosted/))

Hosted shmem gives your memory an account: sign in from each machine with `shmem login`, and from the Claude app with the shmem connector, and they all share the same memory. We run the server, and it answers your questions: you don't need an API key, and we cover the LLM cost for now. Access is invite-only while the service is in its early period, so requests go through a short form.

The form links the [Hosted Terms](../hosted-terms/), which you agree to when you submit it. They let us use the memory in your account to train and improve our models [unless you opt out](../hosted-terms/#ai-training-opt-out), which you can do by emailing [hello@secondmoment.ai](mailto:hello@secondmoment.ai).

[**Open the access request form →**](https://tally.so/r/1AgOvb)

## What happens next

1. **You submit the form** — a couple of sentences on your use case and team size.
2. **We review and approve** — usually within a day. Access is manual for now so we can keep the experience tight while the service is young.
3. **You sign in with the email you requested access with.** There's no token or API key to copy. On each machine, run

   ```bash
   curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_LOGIN=1 sh
   ```

   and finish in the browser. If shmem is already installed, `shmem login` is enough. In the Claude app, add the connector `https://shmem.secondmoment.ai/mcp` under **Settings → Connectors** ([details](../claude-app/)).

See [Hosted shmem](../hosted/) for what the service does, what it stores, and how team sharing works.

## Want to keep everything on your own machine?

If data residency matters — you'd rather your memories never leave your laptop — skip the form and stay local. [Get Started](../get-started/) walks through the shell installer; you bring your own LLM (an API key, a signed-in Claude Code or Codex, or a local model) and nothing is stored on our servers.
