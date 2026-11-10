---
name: shmem-memory
description: Persistent memory for AI agents — store conversations, recall decisions, ask questions about past work. Use when starting a session, referencing past work, making decisions, or debugging.
license: Apache-2.0
metadata:
  author: second-moment-ai
  version: "1.0"
---

# shmem Memory Skill

shmem is an external memory system for LLMs with multi-index retrieval. It provides portable, human-readable long-term memory that works across different LLM providers.

## When to Use

- **Start of session** — Ask what was last worked on: `ask_memory "What was the last thing we worked on?"`
- **User references past work** — Look up prior decisions: `ask_memory "What approach did we try for the split logic?"`
- **Before architectural decisions** — Check for prior context: `ask_memory "What trade-offs did we consider for the index design?"`
- **When debugging** — Search for related issues: `ask_memory "Have we seen this error before?"`

## Core Tools

On a local shmem-mcp with a hosted remote configured, `ask_memory` and `recall_memory` pull the latest remote changes — your other machines' writes, teammates' shares, and facts their owners unshared or deleted — before they answer, and the server also syncs in the background every couple of minutes. There is no need to run `shmem pull` first.

### ask_memory (preferred for questions)

Asks a natural language question and returns a grounded answer synthesized from stored facts. This is the primary tool for querying memory.

**Parameters:**
- `question` (required): Natural language question about past conversations or stored information
- `caller_user` (optional): Filter to facts stored by a specific user
- `caller_agent` (optional): Filter to facts stored by a specific agent

**Example:**
```
ask_memory question="What rate limiting approach did we settle on for the API?"
```

Returns a synthesized answer with citations to specific facts and timestamps.

### recall_memory (for raw facts)

Retrieves raw facts matching a query. Use when you need the actual stored data rather than a synthesized answer — for example, scanning recent entries or when ask_memory's synthesis is not needed.

**Parameters:**
- `query` (required): Natural language search query
- `max_facts` (optional): Maximum number of facts to return (default: all matching)
- `token_budget` (optional): Maximum tokens to return; uses greedy packing to maximize relevance per token
- `caller_user` (optional): Filter to facts stored by a specific user
- `caller_agent` (optional): Filter to facts stored by a specific agent

**Example:**
```
recall_memory query="database migration" max_facts=10
```

Returns raw facts with IDs, timestamps, sources, and content.

### add_memory (explicit storage only)

Stores a new fact in memory. Only use when the user explicitly asks to remember something.

**Parameters:**
- `content` (required): The memory content to store
- `source` (optional): Origin — one of "user", "llm", "tool" (default: "user")

**Example:**
```
add_memory content="The team decided to use PostgreSQL for the auth service due to ACID requirements." source="user"
```

### delete_memory

Deletes facts by ID. Use `recall_memory` first to find the fact IDs.

On a local shmem-mcp, a fact in a shared space is first retracted from every space the user can write to, so its readers drop their copies. A fact still held by a space the user can only read is kept, and the result says so; tell the user the space's owner has to remove it. On an authenticated hosted server, the server retracts the fact from every shared project of the user's that holds it, and the result lists each project it was retracted from.

**Parameters:**
- `fact_ids` (required): List of fact IDs to delete

### get_stats

Returns memory store statistics (fact count, keyword / temporal / embedding index sizes).

### list_sources

Counts memories grouped by source type (user, llm, tool).

## What NOT to Do

- **Do not call add_memory for every message.** Conversation hooks save messages automatically. Calling add_memory creates duplicates.
- **Do not store entire files.** Facts have a 1MB size limit and large content degrades retrieval quality. Store summaries or key decisions instead.
- **Do not use recall_memory when ask_memory suffices.** ask_memory retrieves facts, formats them with timestamps and session context, and synthesizes a grounded answer. It is almost always the better choice for questions.

## Setup

Install shmem; `shmem install` wires every agent it finds, including the MCP server:

```bash
brew install second-moment-ai/tap/shmem
shmem install
```

### MCP Configuration

Add to your Claude Desktop or Claude Code MCP configuration:

```json
{
  "mcpServers": {
    "memory": {
      "command": "shmem-mcp",
      "env": {
        "SHMEM_PROJECT": "my-project",
        "SHMEM_QA_PROVIDER": "anthropic",
        "SHMEM_QA_MODEL": "claude-haiku-4-5-20251001"
      }
    }
  }
}
```

API keys go in `~/.shmem/.env`:

```bash
ANTHROPIC_API_KEY=sk-ant-api03-...
```

### Key Environment Variables

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_QA_PROVIDER` | LLM provider for QA: `anthropic`, `openai`, `gemini`, `ollama` | `ollama` |
| `SHMEM_QA_MODEL` | Model for QA synthesis | provider-specific |
| `SHMEM_PROJECT` | Active memory project | — |

## Examples

### Starting a new session

```
User: Let's continue working on the auth service.
Agent action: ask_memory question="What was the last thing we worked on for the auth service?"
Response: "In the March 15 session, you implemented JWT token rotation and were debugging a race condition in the refresh endpoint. The last commit was 'fix: token refresh mutex'."
```

### Checking past decisions

```
User: Why did we choose Redis for the cache layer?
Agent action: ask_memory question="Why did we choose Redis for the cache layer?"
Response: "In the February 20 session, you evaluated Redis vs Memcached. Redis was chosen for its persistence options and pub/sub support needed for cache invalidation across services."
```

### Explicit memory storage

```
User: Remember that we need to migrate the users table before the v2 release.
Agent action: add_memory content="Need to migrate the users table before the v2 release." source="user"
Response: Stored.
```

### Scanning recent activity

```
Agent action: recall_memory query="recent changes" max_facts=5
Response: Returns the 5 most relevant facts about recent changes, with timestamps and sources.
```
