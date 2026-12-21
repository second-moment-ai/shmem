# Request hosted access

> **New to shmem? [Start local first.](../get-started/)** A local install sets up capture and imports your existing history, so your agent remembers your work right away — that's the fastest way to see what shmem does. Sign in to an account once you want your memory on other machines, in the Claude app, or shared with a team. ([Why?](../hosted/))

Hosted shmem gives your memory an account: sign in from each machine with `shmem login`, and from the Claude app with the shmem connector, and they all share the same memory. We run the server and cover the LLM cost of answers it synthesizes. Access is invite-only while the service is in its early period, so requests go through a short form.

[**Open the access request form →**](https://shmem.secondmoment.ai/signup/)

## What happens next

1. **You submit the form** — a couple of sentences on your use case and team size — and confirm your email from the link we send.
2. **We review and approve** — usually within a day. Access is manual for now so we can keep the experience tight while the service is young.
3. **You sign in with the email you requested access with.** There's no token to copy: on each machine with shmem installed, run

   ```bash
   shmem login
   ```

   and finish in the browser. In the Claude app, add the connector `https://shmem.secondmoment.ai/mcp` under **Settings → Connectors** ([details](../claude-app/)).

See [Hosted shmem](../hosted/) for what the service does, what it stores, and how team sharing works.

## Want to keep everything on your own machine?

If data residency matters — you'd rather your memories never leave your laptop — skip the form and stay local. [Get Started](../get-started/) walks through the shell installer; you bring your own LLM API key and nothing is stored on our servers.
