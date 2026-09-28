# Request hosted access

> **New to shmem? [Start local first.](../get-started/)** A local install sets up capture and imports your existing history, so your agent remembers your work right away — that's the fastest way to see what shmem does. Go hosted once you want to share memory with a team, use it across machines, or run somewhere you can't install a binary. ([Why?](../hosted/))

Hosted shmem gives your agent long-term memory through a single MCP URL — no binary, no API key, nothing to run. We run the server and cover the LLM cost. Access is approved manually while the service is in its early period, so requests go through a short form.

[**Open the access request form →**](https://tally.so/r/1AgOvb)

## What happens next

1. **You submit the form** — a couple of sentences on your use case and team size.
2. **We review and approve** — usually within a day. Access is manual for now so we can keep the experience tight while the service is young.
3. **You get an email** with your MCP URL and a bearer token, plus a one-paragraph getting-started note.
4. **You paste one line into your agent** and it can remember across sessions:

   ```bash
   claude mcp add --transport http shmem \
     https://shmem.secondmoment.ai/mcp \
     --header "Authorization: Bearer <your-token>"
   ```

No binary install, no API key of your own, no config file. See [Hosted shmem](../hosted/) for what the service does, what it stores, and how team sharing works.

## Want to keep everything on your own machine?

If data residency matters — you'd rather your memories never leave your laptop — skip the form and stay local. [Get Started](../get-started/) walks through the shell installer; you bring your own LLM API key and nothing is stored on our servers.
