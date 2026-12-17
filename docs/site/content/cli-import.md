# shmem import

Import conversation history or local files into shmem from these sources:

| `--from` | What it imports |
|----------|-----------------|
| `claude-code` | JSONL transcripts from `~/.claude/projects/` |
| `cursor` | Cursor IDE chat history from `~/Library/Application Support/Cursor/User/` |
| `codex-cli` | OpenAI Codex CLI rollouts from `~/.codex/sessions/` (or `$CODEX_HOME`) |
| `grok` | Grok Build sessions from `~/.grok/sessions/` (or `$GROK_HOME`) |
| `cline` | Cline VS Code extension + Cline CLI conversation history |
| `chatgpt` | One-shot import from a ChatGPT export `.zip` (auto-detected under `~/Downloads/`) |
| `github` | The auth'd user's PRs, issues, and review comments via the `gh` CLI |
| `files` | One fact per paragraph from `.md` / `.txt` (or anything via `--include`) files and directories. Pipe-friendly — accepts paths via positional args or stdin. |
| `snapshot` | A project's memory exported as NDJSON, one fact per line, keeping each fact's original date and metadata. Reads a file, or `-` for stdin. |
| `agentgateway` | LLM conversations from an [agentgateway](https://agentgateway.dev) request-log database (`--db`) |
| `muse` | Muse chat history: the history pages the Muse agent receives, saved as-is, or items one per line. Keyed by chat and sequence number. Reads files, or `-` for stdin. |

Common flags:

| Flag | Description | Default | Applies to |
|------|-------------|---------|------------|
| `-p, --project` | Target shmem project (creates if missing) | Current project (via `.shmem/project` walk-up), then `default` | all |
| `--dry-run` | Show what would be imported without writing | — | all |
| `--since TIME` | Only import items after this time: a date such as `2026-01-01` (local midnight), an RFC3339 time, or a window such as `30d` (see [Time arguments](../cli/#time-arguments)) | — | `claude-code`, `cursor`, `codex-cli`, `grok`, `cline`, `opencode`, `chatgpt`, `github`, `agentgateway` |

## `--from agentgateway`

Backfills conversations an [agentgateway](https://agentgateway.dev) proxy has
already recorded, so a team that runs one has memory on day zero instead of
after a month of capture.

```bash
shmem import --from agentgateway --db ./agw-logs.db --dry-run     # preview
shmem import --from agentgateway --db ./agw-logs.db --since 2026-08-10
shmem import --from agentgateway --db ./agw-logs.db --include-system
```

| Flag | Description |
|------|-------------|
| `--db` | Path to the agentgateway request-log SQLite file (required) |
| `--limit` | Stop after this many rows (0 = all) |
| `--include-system` | Also import system-role prompts, which repeat on every call |

Requires the gateway to be persisting requests, with content capture on:

```yaml
config:
  database:      { url: /var/lib/agentgateway/logs.db }
  logging:
    database:    { url: /var/lib/agentgateway/logs.db }
frontendPolicies:
  accessLog:
    database:
      llm: full          # without this, rows carry metadata but no conversation
```

Two limits worth knowing before you plan around this:

- **Conversations only.** agentgateway writes this table for LLM (`ai`
  backend) traffic. MCP tool calls never reach it, so historical tool
  activity is not recoverable — only `shmem gateway serve` sees those, live.
- **Postgres is not supported yet.** agentgateway treats a `postgres://` URL
  as Postgres and anything else as SQLite; shmem reads the SQLite form.

Identity comes from the gateway's `agentgateway_user` and `agentgateway_group`
columns, which are populated only when an auth policy (`apiKey`, `jwtAuth`,
`basicAuth`) is attached to the route carrying the traffic. A route with no
auth policy yields anonymous facts.

## `--from claude-code`

```bash
shmem import --from claude-code                      # one shmem project per Claude project dir (default)
shmem import --from claude-code --project mywork     # all Claude history into one shmem project
shmem import --from claude-code --dry-run            # preview
shmem import --from claude-code --since 2026-01-01   # only sessions after this date
shmem import --from claude-code --claude-project "-Users-me-repos-myrepo"  # filter
```

| Flag | Description | Default |
|------|-------------|---------|
| `--claude-project` | Filter to a specific Claude project directory name | — |

Without `--project`, each Claude project directory becomes its own shmem project. With `--project`, all sessions land in one project. Parse-and-insert — no LLM calls, so it's fast.

## `--from cursor`

```bash
shmem import --from cursor                      # one shmem project per Cursor workspace (default)
shmem import --from cursor --project mywork     # all Cursor history into one shmem project
shmem import --from cursor --since 2026-01-01   # only sessions after this date
shmem import --from cursor --dry-run            # preview
```

Reads Cursor's local chat database under `~/Library/Application Support/Cursor/User/`. Without `--project`, each workspace folder becomes its own shmem project (named from the workspace path). With `--project`, all sessions land in one project.

## `--from codex-cli`

```bash
shmem import --from codex-cli                       # all rollouts, routed per-cwd into shmem projects (default)
shmem import --from codex-cli --project mywork      # all rollouts into one shmem project
shmem import --from codex-cli --since 2026-04-21    # only sessions after this date
shmem import --from codex-cli --dry-run             # preview
```

Walks `~/.codex/sessions/` (or `$CODEX_HOME/sessions/`) for rollout JSONL files. Without `--project`, each session is routed into a shmem project derived from the session's recorded `cwd`. With `--project`, all sessions land in one project.

## `--from grok`

```bash
shmem import --from grok                       # all sessions, routed per-cwd into shmem projects (default)
shmem import --from grok --project mywork      # all sessions into one shmem project
shmem import --from grok --since 30d           # only sessions active in the last 30 days
shmem import --from grok --dry-run             # preview
```

Reads each session's update log under `~/.grok/sessions/` (or `$GROK_HOME/sessions/`): your prompts, Grok's replies, and one line per tool call (the tool and its arguments, not its output). Reasoning is skipped. Without `--project`, each session goes to the shmem project its working directory maps to. A subagent's session is imported too, with its opening prompt saved as the agent's words. Sessions the capture hooks already saved are not duplicated; an import over them adds only what the hooks don't save, such as Grok's remarks between tool calls. A reply Grok is still writing when the import runs is left for the next import. `grok-build` works as an alias.

## `--from chatgpt`

```bash
shmem import --from chatgpt                                # auto-detect chat-data*.zip in ~/Downloads/
shmem import --from chatgpt ~/Downloads/chat-data.zip      # explicit path
shmem import --from chatgpt ~/Downloads/chat-data.zip --project mywork
shmem import --from chatgpt --since 2026-01-01
shmem import --from chatgpt --dry-run
```

One-shot import (not realtime) of a ChatGPT export archive. Get the archive at [chat.openai.com/settings → Data Controls → Export](https://chat.openai.com/settings) — OpenAI emails you a download link to a `.zip` containing `conversations.json`. The importer reads that file and emits one fact per user / assistant text turn on the main thread of each conversation (forks abandoned via the in-app edit button are skipped via `current_node` walk).

| What's imported | What's skipped (counted, not failed) |
|---|---|
| Text turns from `user` and `assistant` authors | `system` / `tool` author turns |
| `content_type=text` content | `multimodal_text` (images), code interpreter output, `tether_quote`, etc. |

Without `--project`, facts land in the current project (via the `.shmem/project` walk-up, then `default`); there's no per-conversation routing because ChatGPT exports carry no cwd / workspace hint. With `--project`, every fact gets that tag.

Auto-detection scans `~/Downloads/` for `chat-data*.zip` (older OpenAI naming) and `data-*-batch-*.zip` (current naming, mid-2026); ambiguous matches fail with a list so you can pick one explicitly.

## `--from github`

```bash
shmem import --from github                      # everything you authored, into the current project
shmem import --from github --per-repo           # one shmem project per GitHub repo
shmem import --from github --org acme           # restrict to a single org
shmem import --from github --repo acme/api --repo acme/web    # restrict to specific repos (repeatable)
shmem import --from github --since 2026-01-01   # only items after this date
shmem import --from github --dry-run            # preview
```

| Flag | Description | Default |
|------|-------------|---------|
| `--per-repo` | Route each GitHub repo into its own shmem project, named `owner-repo` | `false` (everything into the current project) |
| `--org` | Restrict to all repos in a single organization | — |
| `--repo OWNER/REPO` | Restrict to specific repos (repeatable) | — |

Pulls your own GitHub writing via the [`gh` CLI](https://cli.github.com/) — you must have `gh` installed and authenticated (`gh auth login`). If `gh` is missing or logged out, the import prints a note and exits without importing anything.

**What it imports.** The search is scoped to `--author=@me`, so the corpus is the PRs and issues *you opened*, plus the bodies of your own comments and reviews on them. Two consequences worth knowing before you rely on it:

- **Review work on other people's PRs is not imported.** A PR someone else opened, where you left a detailed review, never enters the corpus — the search never surfaces it.
- **Only your side of a thread is kept.** Replies from other people are filtered out, so an issue you filed imports your question but not the maintainer's answer.

Facts carry no diffs, patch content, or commit messages — titles and prose only. Each is tagged `imported_from=github` with the repo, item number, and URL in metadata, and timestamped with the item's GitHub creation time. Re-running is safe: imports dedupe on content, so unchanged items are skipped.

Note that `--since` filters on when an item was *created*, not when you last touched it — a long-running issue opened before the cutoff is excluded even if you commented on it yesterday.

## `--from files`

```bash
shmem import --from files ~/notes ~/docs                          # walk dirs into the current project
shmem import --from files --project notes ~/notes                 # into a named project
find ~/notes -name '*.md' | xargs shmem import --from files -p notes
find ~/notes -name '*.md' | shmem import --from files -p notes    # or via stdin (no positionals)
shmem import --from files --include .md,.org ~/notes              # custom extensions
```

| Flag | Description | Default |
|------|-------------|---------|
| `--include` | Comma-separated extensions for directory walks. Explicitly-named files are always ingested regardless. | `.md,.txt` |

One fact per paragraph (paragraphs separated by blank lines). Paragraphs shorter than 10 characters are skipped. Each fact carries `source_file=<path>` metadata. Timestamps come from each file's mtime so re-importing the same file dedupes correctly.

If no positional args are given, `shmem import --from files` reads newline-separated paths from stdin until EOF — designed for `find ... | xargs ...` and `find ... | shmem import ...` workflows.

Symlinks: a link inside a folder you import is followed only when its target is inside that folder too, so a linked notes vault imports whole while a link out to, say, `~/.aws/credentials` does not. A symlinked file passed directly (including from `find`) is skipped and listed; pass its target to import it. A symlinked folder passed directly is imported from its target.

## `--from snapshot`

```bash
shmem import --from snapshot shmem-history.ndjson --project shmem-history   # into a project of its own
shmem import --from snapshot --dry-run shmem-history.ndjson                  # count, write nothing
cat history.ndjson | shmem import --from snapshot -p history -               # from stdin
```

A snapshot is a project's memory as a file, such as one downloaded from a public history page: NDJSON, one fact per line. Each line is a JSON object:

| Field | Required | Meaning |
|-------|----------|---------|
| `content` | yes | The fact's text |
| `timestamp` | no | RFC 3339 time or `YYYY-MM-DD`. Facts keep their own dates, so the history keeps its shape; a missing or unreadable time becomes now |
| `source` | no | `user`, `llm`, or `tool` (default `tool`) |
| `id` | no | The fact's id in the snapshot, kept as `snapshot_id` metadata. A later import of the same store's facts links a child to its parent by it |
| `metadata` | no | Key/value pairs; string values are kept, others dropped. The keys shmem stamps itself (`via`, `replica`, `author_stamp`, `dedup_key`, `import_key`, `snapshot_id`, which is set again from `id`, and copies of the identity fields below; see [Metadata filters](../mcp-server/#metadata-filters)) are dropped too. The [provenance stamps](../how-it-works/#provenance-stamps) (`stamp_*`) and shmem's reserved keys, such as `distilled_from` or `session_id`, are kept: a snapshot is your own data |

Rows saved from the `list_facts_since` MCP tool load as they are. Their ownership and placement fields (`owner_user`, `caller_user`, `caller_agent`, `project`, `dedup_key`) are ignored: you own what you import (facts are stamped with your `SHMEM_CALLER_USER`, like other imports), and it lands in `--project`, or your current project if you don't pass one. Pass `--project` to keep a memory you load apart from your own. Records whose `metadata.kind` is `share-event` are sharing bookkeeping and are skipped, as are lines that aren't a JSON object with `content`. Each fact gets `imported_from=snapshot` and an `import_key` derived from the record, and loading the same snapshot twice imports nothing new.

## `--from muse`

```bash
shmem import --from muse --project muse-main ~/.shmem/muse/pending.json
shmem import --from muse --muse-chat <chat-id> --project muse-main items.jsonl   # items without chat_id
```

Muse keeps its chat history server-side, so the Muse agent pages it and saves what it gets ([Muse](../muse/) covers the capture job). A file holds any mix of JSON values, back to back or in an array:

- **History pages**, exactly as the history API returns them: `{"chat_id": …, "turns": [{"id": …, "items": [...]}]}`. Items take the page's `chat_id` and their turn's `id`.
- **Single items**, such as one per line.

Each item has these fields:

| Field | Meaning |
|-------|---------|
| `chat_id` | The chat. From the page, the item, or `--muse-chat` |
| `seq` | The item's sequence number in the chat |
| `role` | `user`, `assistant`, or `developer` |
| `occurred_at_ms` | When it was said, in Unix milliseconds; the fact's date |
| `content` | The message text |

Each item becomes one fact, however long, with `imported_from=muse`, `conversation_id`, `seq`, `turn_id`, and an `import_key` of chat and sequence number. So an item imported twice, or in two overlapping pages, is stored once. `developer` items (scheduled-job deliveries, background handoffs, runtime notices) are skipped unless you pass `--include-system`. An item with an unknown role or no `occurred_at_ms` is skipped and counted, so one odd item doesn't stall a capture job. Invalid JSON, or an item with no `seq` or no chat, fails the whole import, since such an item can't be keyed. On a signed-in machine the new facts are pushed to your account, as live captures are.

After the facts are saved, the import advances a per-chat watermark, `~/.shmem/muse/watermark.json` (`{"chats": {"<chat_id>": {"last_seq": N}}}`), to the highest `seq` it handled, never lowering it. The capture job reads it to know where to stop paging, and never writes it. A failed or `--dry-run` import leaves it alone. `--muse-watermark PATH` uses another file, and `--muse-watermark ""` none.
