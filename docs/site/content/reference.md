# Reference

The `shmem` and `shmem-mcp` binaries expose the same memory system through two interfaces: a shell-callable CLI (for Claude Code, Codex, GitHub Copilot CLI, Antigravity, scripts) and an MCP server (for Claude Desktop, Cursor, hosted teams). The pages below cover both, then the transports and environment variables that configure them.

For which of these surfaces we promise not to break — and what happens when we have to — see [compatibility](../compatibility/).

## Pages

- [CLI](../cli/) — every `shmem` command and flag
  - [shmem import](../cli-import/) — bring in existing history
  - [shmem gateway serve](../cli-gateway/) — capture from an LLM gateway
  - [shmem admin](../cli-admin/) — status, models, projects, groups
- [MCP server](../mcp-server/) — the `shmem-mcp` tools and their arguments
- [Transports](../transports/) — stdio, SSE and streamable HTTP
- [Environment variables](../environment/) — everything `shmem` and `shmem-mcp` read
- [Compatibility](../compatibility/) — what we promise not to break
