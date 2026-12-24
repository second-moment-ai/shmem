# How it Works

## Architecture overview

```
Agent (Claude Code, Cursor, etc.)
  │
  ├── add_memory ──→ FactStore (SQLite, WAL mode)
  │                      │
  │                      ├──→ KeywordIndex (SQLite FTS5, BM25 + porter)
  │                      ├──→ TemporalIndex (time-sorted, recency)
  │                      └──→ EmbeddingIndex (dense vectors)
  │
  ├── recall_memory ──→ Multi-index retrieval ──→ Ranked facts
  │
  └── ask_memory ──→ Question-Answering Pipeline
                       ├── Retrieve facts (multi-index)
                       ├── Cut each fact to its relevant ~4,000 bytes
                       ├── Format context (timestamps, sessions)
                       ├── Build prompt
                       ├── Generate answer (LLM)
                       └── Extract clean answer
```

## Storage

### Facts

Facts are the atomic unit of memory. Each fact is a piece of text with metadata:

- **Content**: The actual text (a user message, agent response, or tool output)
- **Source**: `user`, `llm`, or `tool`
- **Timestamp**: When the fact was stored
- **Caller**: Who stored it (user identity + agent name)
- **Metadata**: String key/value pairs, including the agent's `session_id` and the provenance stamps below. Hooks also record `subagent_id` (Claude Code, for a fact captured inside a subagent) and `transcript_path` (home-relative) when the agent sends them. Like `session_id`, these stay with the author when a fact is shared

#### Provenance stamps

Each captured fact records where it was captured, in metadata keys prefixed `stamp_`. Hooks and `shmem add` record what they can work out from the agent's working directory and environment; anything that can't be determined is left off.

| Key | Value |
|-----|-------|
| `stamp_repo` | The git repository's origin as `host/owner/name` (`github.com/acme/billing`). SSH and HTTPS spellings normalize to the same value, credentials are never kept, and a linked worktree reports its main repository. A repository with no remote records its root directory (`~/src/notes`). Absent outside a repository. |
| `stamp_branch` | The checked-out branch. Absent when HEAD is detached. |
| `stamp_dir` | The agent's working directory, relative to home (`~/src/billing/svc`). |
| `stamp_host` | The machine's short hostname. |
| `stamp_cloud` | The hosted environment the agent runs in: `claude-code-cloud` (`CLAUDE_CODE_REMOTE=true`), `codespaces` (`CODESPACES=true`), or `github-actions` (`GITHUB_ACTIONS=true`). Absent elsewhere. |
| `stamp_project_source` | How the fact's project was chosen: `marker` (a `.shmem/project` file), `env` (`SHMEM_DEFAULT_PROJECT`, or the deprecated `SHMEM_PROJECT`), or `fallback` (the default project). |
| `stamp_app_project` | The Claude app project the agent reported working in, via the `app_project` input of `add_memory` or `session_digest`. |

Git state is read from the repository's `.git` files, not by running `git`, so stamping never slows a hook. Other write paths stamp only what they can vouch for:

- `shmem add --batch` stamps `stamp_host` and `stamp_cloud`, plus `stamp_project_source` for records that don't name a project. A batch is often a bulk or historical load, so the checkout it runs in says nothing about its records; repo, branch and dir come only from the records' own metadata, which always wins.
- A local stdio MCP server stamps `stamp_host`, `stamp_cloud` and, when the call names no project, `stamp_project_source`. For the agents known to say where their session is rooted, it also stamps that root's `stamp_repo` and the `stamp_branch` checked out at the time of the call (or `stamp_dir` when the root isn't a repository), and the agent's `session_id`:

  | Agent | Session root | `session_id` |
  |-------|--------------|--------------|
  | Claude Code | `CLAUDE_PROJECT_DIR` | `CLAUDE_CODE_SESSION_ID` (the id when the server started) |
  | Codex | the server's working directory (the session's `-C` directory) | sent with each tool call |
  | Gemini CLI | the server's working directory (where Gemini was started) | — |

  Other clients get neither: their server's working directory says nothing reliable about where the agent works. A call may not set `session_id` itself: the key is reserved for shmem.
- A remote MCP server stamps only `stamp_app_project`.

Stamps are ordinary metadata, so a [metadata filter](../mcp-server/#metadata-filters) narrows a read to them: `shmem ask "why did we cap retries?" --meta stamp_repo=github.com/acme/billing`.

Stamps belong to the fact's owner. They sync to the owner's own server copy with the rest of the metadata, but are removed from every copy that reaches another account: a fact shared into someone else's space, a fact written directly into another user's project, and any fact a teammate reads from a shared space. A teammate can't filter a read of your project on `stamp_*` keys either.

When you ask a question, the answering model sees your own facts' stamps as a short provenance line — `github.com/acme/billing (branch fix/retry-cap) · on laptop · app: Q4 pricing` — so it can say where work happened. A teammate's stamps are removed before the model sees anything, whether the answer runs on your machine or on a server, and their facts' citations show who they came from instead of a repository. Asking in another account's project, its facts reach the model with only the metadata their audience may see, as `get_facts` would show them to you.

Facts are immutable — insert or delete only, never modified. They're stored in SQLite with WAL mode for concurrent reads.

Atomicity matters for retrieval, not just storage. The keyword index ranks whole facts, so each fact needs to carry the names and keywords it should be found by. One self-contained statement per fact keeps every entity at the surface; a paragraph that packs several facts together ("Batch of facts: (1)… (2)… (3)…") buries them — BM25 sees one long, diluted document, the write succeeds, and reads quietly miss. Writers (integrations especially) should split multi-fact content into separate writes rather than storing it as one blob.

### Projects

Projects provide namespace isolation. Each project gets its own SQLite database and index files. The default project lives at `~/.shmem/projects/default/`.

Switch projects via a `.shmem/project` file at your repo root (written by `shmem init` and discovered by walking up from the current directory), `SHMEM_DEFAULT_PROJECT` for global mode, or the `shmem admin project` command. The legacy `SHMEM_PROJECT` env var is deprecated for the `shmem` CLI but still the canonical config mechanism for `shmem-mcp` server instances.

## Retrieval

shmem uses a keyword index, a temporal index, and an embedding index by default. Each captures a different signal:

### Keyword index

A persisted SQLite FTS5 index with BM25 ranking and porter stemming. Fast, deterministic, and works well for specific terms. Because it's a SQLite index maintained by triggers, it's kept current at write time — no rebuild-from-scan when a process starts.

- BM25 ranks matches by term rarity and frequency
- porter stemming matches word variants (e.g. "running" ↔ "run")
- User messages receive a configurable boost (they tend to carry more signal)

### Temporal index

Time-sorted index for recency queries and context expansion.

- Returns recent facts with recency scoring (most recent = highest score)
- Supports range queries (facts between two timestamps)
- Context expansion: given an anchor fact, retrieves the facts around it (like `grep -C`). For a fact with a `session_id` these are its neighbours in the same session, in the order they were captured; for one without, its neighbours in time across the store

### Embedding index

**On by default.** A dense-vector similarity index that bridges the vocabulary gap keyword search can't — matching facts by meaning even when they share no words with the query. With nothing configured it uses POTION `potion-retrieval-32M`: a static embedder that runs in-process, with no API key, no daemon and no network at query time. Its model files (~125 MB) are downloaded once from Hugging Face and cached under the user cache directory (override with `GO_POTION_HOME`).

The download never holds up a read or a write. The first recall that needs the model finds it missing, starts a detached `shmem admin embed` to fetch it, and runs keyword + temporal only; a failed or offline attempt is retried after 30 minutes. Hooks don't recall, so capture never touches the model. `SHMEM_EMBED_DOWNLOAD=off` stops the background download. An HTTP server (`shmem-mcp --transport streamable-http`) does not download the default model: it logs at startup that recall is keyword-only, and `shmem admin embed`, run with the server's environment, fetches the model and embeds the store. A server whose `SHMEM_EMBED_MODEL` names a POTION model explicitly downloads it in the background on first recall, as it did before POTION became the default.

Set `SHMEM_EMBED_MODEL` to use another embedder (local Ollama or a hosted API); if your QA/LLM provider has no embeddings API (`anthropic`, `bedrock`, `gemini`, …), also set `SHMEM_EMBED_PROVIDER`. `SHMEM_EMBED_MODEL=off` turns the index off. `shmem admin status` reports the index's state and how much of the store is embedded on its `Embeds:` line. [When the embedder is misconfigured](../llm-providers/#when-the-embedder-is-misconfigured) lists what each misconfiguration shows, and where it shows nothing.

When an embedding setting you chose can't take effect (a provider with no model, a misspelled model name, a missing key, an Ollama server that is down, a model you set that can't download), shmem keeps answering from keyword search and says so: a warning on stderr at the first recall, a note in the first `recall_memory` or `ask_memory` result of a local MCP session, the `Embeds:` line of `shmem status`, `embed_status` in `shmem status --json`, the `shmem install` summary, a banner in the dashboard, and an HTTP server's log. `get_stats` shows it too. The default model is not a setting you chose: while it is missing (still downloading, or kept away by `SHMEM_EMBED_DOWNLOAD=off`), `status` shows a quiet note and nothing warns. Set `SHMEM_EMBED_MODEL=off` to run keyword-only on purpose.

- Facts are embedded once; vectors are persisted in SQLite and only new facts are embedded on later runs (no re-embedding the whole corpus)
- A recall spends at most half a second embedding facts that have no vector yet, so a store with a large backlog (an upgrade, a big import) is embedded over several recalls; `shmem admin embed` embeds it all at once
- Keyword and embedding rankings are fused by rank (reciprocal rank fusion, RRF), since BM25 and cosine scores aren't on one scale. The POTION ranking has weight 0.2 against keyword's 0.4 (`SHMEM_EMBED_WEIGHT` overrides). The weight was the best of those tried with POTION in a retrieval study over coding-agent stores, where 0.4 scored lower; Ollama and OpenAI embedders, which the study did not measure, keep 0.4
- Vectors live in `sqlite-vec` `vec0` tables, one per model, and the nearest-neighbour search runs inside SQLite: it is exact, by cosine similarity, and loads no vectors into memory. Only vectors the store refused to save (a failed write, or a read-only store) are kept and searched in memory

**Full-scan mode**: Below 10K facts, shmem scores all facts directly rather than using the capped index lookup. This is faster and more accurate for small datasets.

### Multi-index fusion

When you query `recall_memory`, shmem runs the enabled indexes and merges results:

1. Keyword index returns BM25-ranked matches
2. Temporal index returns recency-scored facts
3. Embedding index returns similarity-ranked facts (none while the model is downloading, or with embeddings off)
4. Results are deduplicated and ranked by combined score
5. Token budget packing selects the highest-scoring facts that fit within the budget

Multi-hop questions, which span several topics, are the hardest case: the facts that answer them often share no keywords with each other, so no single index ranks them all highly.

## Question-answering pipeline

`ask_memory` goes beyond raw retrieval. It runs a full question-answering pipeline:

### 1. Fact budget and questions about the asker

Every question gets the same fact budget, the same ranking, and the same
prompt. The budget is 240 facts by default: a base of 120, doubled because
each fact is cut to about 4,000 bytes (`SHMEM_QA_SIZE_LIMIT`). An explicit
`--max-facts`, or `SHMEM_QA_MAX_FACTS`, replaces it and is used as given.
The one exception is a question about the person asking ("who am
I?", "what do you know about me?"). Such a question shares no keywords with
the asker's own facts, so Ask also samples the asker's own statements from
across their history and puts them ahead of the keyword-ranked facts. The
question type reported by `--json` and `ask_memory` is `self` for these and
`default` for every other question.

### 2. Fact retrieval

Multi-index retrieval finds the most relevant facts for the question. A
question about recent work ("what was the last thing we worked on?") lifts
newer facts as it does: each match's score is multiplied by
1 + 2^(−age / 6 hours).

### 3. Ranking

Before the fact budget is cut, the facts are ranked again, with no model
call:

1. **Light reranker.** The top 300 are rescored from three things: their
   place in the fused ranking, BM25 of the question's words against the
   fact, and the fact's length as the reader will get it, so a long fact
   must earn the budget it takes. Facts that matched nothing, which a
   small store's full scan adds below the matches, keep their places.
   For a question about recent work, the recency lift is applied again to
   the rescored order, so the rescoring does not undo it.
2. **Repeat folding.** Exact repeats captured within 10 minutes of each
   other fold into one: the same text after case-folding and collapsing
   whitespace, so punctuation, signs, operators, numbers and word order
   all count (`err == nil` and `err != nil` stay apart). The newest copy
   is kept, in the place of the highest-ranked one. The same text further
   apart in time is an event that happened again, and every copy is kept.
3. **Links.** The top 20 facts (not counting any that matched nothing in
   the question) pass part of their score to related facts. Facts that
   answer a question together can then enter the budget even when each
   matches the question weakly. At most 20 facts enter this way, none
   that repeats a fact already ranked, and the budget does not grow.

   Same-session links are on by default, with a span of 10
   (`SHMEM_QA_SESSION_LINKS` sets another span from 1 to 100, or `off`):
   each of those top facts passes a share to the
   facts captured in its own session within that many places of it,
   before or after, in the order they were captured: the steps of one
   piece of work, say, where only one step names what the question asks
   about. A fact with no `session_id` has no session links.

   Identifier links are off by default (`SHMEM_QA_IDENT_LINKS=on` turns
   them on): each of those top facts also passes the same share to the
   facts that share a rare identifier with it: a file path, a commit
   hash, a pull request number like `#392`, a `snake_case` or `camelCase`
   name found in at most 20 facts of the store. A change and the review
   that names the same file, say. They count toward the same 20, and a
   fact linked both ways gets its share once. They are off because a
   shared name is not checked against the question: in a conversation
   whose code turns share names such as `url_for`, those turns passed
   each other enough score to push a direct answer out of the budget.
   Recall scores tool output and harness text lower for most questions,
   and what such a fact receives through a session link is scaled down
   the same way, so a top fact's neighbouring tool output does not crowd
   substantive facts out. What a fact receives through an identifier
   link is never scaled, including a fact linked both ways.
   The lookups read the session-tracking index, a few indexed queries per
   ask whatever the store's size (a few more for each 50 top facts beyond
   the first 50), and link nothing until an upgraded store has finished
   session tracking for its older facts.

   With `SHMEM_QA_PARENT_LINKS=on` (off by default), each of those top
   facts also passes the same share to its parent and up to 3 of its
   children in its session's message tree: the prompt a reply answers,
   the tool call a result came from, the reply that follows. A fact
   captured without message ids has no parent links. These too count
   toward the same 20, and a fact linked more than one way gets its share
   once. What a fact receives through a parent link is scaled down for
   tool output and harness text, as through a session link. The lookups
   read the message-tree index, a few indexed queries per ask whatever
   the store's size (a few more for each 50 top facts beyond the first
   50).
4. The list is cut to the fact budget.

In a retrieval study on labelled questions over real coding-agent stores,
measured with the others on, the identifier links added 2.5 points of
essential-fact recall, the recency prior 1.6, the reranker 0.9 on one
store, and repeat folding 0.2. With same-session links on, identifier
links add 1.1 points there, and turning them off gained 2.5 points of
answer score on BEAM 100K while changing no LoCoMo or LongMemEval
evidence recall. On the LoCoMo benchmark, same-session
links added 3.8 points of evidence recall over identifier links alone;
parent links changed nothing there, since its facts carry no message
tree. Each stage has its own setting
(`SHMEM_QA_RECENCY_PRIOR`, `SHMEM_QA_RERANK`, `SHMEM_QA_IDENT_LINKS`,
`SHMEM_QA_SESSION_LINKS`, `SHMEM_QA_PARENT_LINKS`,
`SHMEM_QA_FOLD_REPEATS`; see
[Environment](environment.md)), and `off` turns it off.

Two further stages call a model, so they are **off by default** and need
nothing until `SHMEM_QA_MODEL_RANKING=on` turns them on with an Anthropic
API key. Query expansion has Claude Haiku 5.5 rewrite the question into a
few short search queries and fuses their recall with the question's; the
model reranker has Haiku grade the top 300 facts for the question after
the light reranker and lifts the useful ones. In the same study the
reranker added 3.8 points of essential-fact recall (95% interval +2.9 to
+4.8) at about $0.009 and 8.6 seconds per question (median, measured with
several questions in flight), and query expansion 1.7 points at about
1.2 seconds. Both stages' calls share one time limit, `SHMEM_QA_MODEL_RANKING_TIMEOUT`
(15 seconds); a call that fails, stops early, or runs past it is skipped,
and the answer comes from the model-free ranking.

The reranker and the links read a **ranking index** kept in side tables of
the store: each fact's identifiers (`fact_idents`), and how many facts
each word appears in (`term_df`), so no question has to scan the store.
Every write indexes the facts it adds, within 100 ms. Because a fact's
identifiers and words land all over those tables, a write appends them
to two small pending tables instead (`ident_pending`, `term_df_pending`),
which costs a page or two, and they are moved into the main tables
hundreds of facts at a time; questions read the pending part too, so
they see exactly what they would if every write had gone straight in.
Whatever a write leaves (a store written before the index existed, a
large import, facts an older shmem wrote) is indexed in the background by
the long-running processes, the MCP server, the dashboard, and
`shmem gateway serve`, newest facts first, and they also move the pending
part in. Where none runs (hooks only), a write that leaves such work, or
256 facts pending, starts a detached `shmem admin rank-backfill` that does
it and exits, so a hook never waits on it. They work only once nothing has used the store for 200 ms, in
batches of about 5 ms while writes are recent, and of about 100 ms once
the store has been quiet for 2 seconds; a stream of writes that never
pauses still lets a small batch through every second. They never wait
for another process's write lock.

Small batches make a large backlog slow, and costly in disk writes, since
each one rewrites the index pages it touches. So a backlog of 1,000 facts
or more (a store from an older version, a large import) is built in large
batches instead: up to 25,000 facts, each kept to about a second in the
background (about 4 seconds for `shmem admin index-build`, which runs the
same build in the foreground) and followed by a 150 ms pause so other
processes' writes get the lock, about 2 to 3 minutes per million facts.
It first finishes the session-tracking backfill, which otherwise runs
about 400 ms of batches per open, in batches kept to the same time. Locally, the detached `shmem admin rank-backfill` runs
it; a long-running process runs it in place, at most one store at a time
(`SHMEM_RANK_BUILDS` on `shmem-mcp`). Either way it holds the store's
`rank-backfill.lock`, and the in-process workers leave a store's facts
alone while another process holds it. A user can keep the old facts out
of the ranking index (`shmem admin index-build --never`); the workers also
leave them while both stages that read the index are off
(`SHMEM_QA_RERANK=off`, `SHMEM_QA_IDENT_LINKS=off`). Neither holds back
session tracking (`SHMEM_RANK_BUILDS=0` on a server does): a write that leaves 1,000 or more facts for it still
starts the detached build, which finishes session tracking and leaves the
old facts out of the ranking index. When it finishes, the build truncates the
write-ahead log, which would otherwise stay at the size of its largest
batch.
An `ask` never indexes: until the backlog is done, the reranker and
the links use what is indexed so far. An identifier found in more than 64
facts is recorded as common and keeps no per-fact rows. Word counts are
not reduced when a fact is deleted. The `facts` table itself is unchanged,
so an older shmem keeps working on the same store.

### 4. Context formatting

Facts are grouped by date and session, with timestamps:

```
=== 2025/02/12 ===
--- Conversation at 17:50 (claude-code) ---
[17:50] [user] Let's go with JWT for auth.
[17:51] [llm] Good choice. Short-lived access tokens with refresh...

=== 2025/02/14 ===
--- Conversation at 09:15 (claude-code) ---
[09:15] [user] What about rate limiting on the JWT endpoint?
```

Sessions are detected automatically: a gap of 30+ minutes between facts starts a new session.

### 5. Answer generation

One prompt, the same for every question, is built and sent to the LLM. It asks the model to answer from the retrieved context, attend to dates and session boundaries, use exact names and numbers, and answer from its own knowledge when the retrieved facts are unrelated.

### 6. Answer extraction

The raw LLM response is parsed to extract a clean answer — stripping chain-of-thought reasoning, removing preambles, and cleaning up formatting.

## Performance

Retrieval is fast enough that the QA model dominates end-to-end latency:

| Metric | Result |
|--------|--------|
| Recall p50 | 0.9ms |
| Insert 1000 facts (batch) | ~17ms |

QA accuracy is measured on [LongMemEval](../benchmarks/) — 500 questions, 50 max
facts, judged by Claude Sonnet 5. Those numbers are regenerated from the run data
on every refresh, so the [benchmarks page](../benchmarks/) is the single source for
them rather than a copy kept here.

The system is designed for datasets from hundreds to millions of facts. Months or years of conversations across several agents lands in the hundreds of thousands, which is an ordinary deployment rather than a stress case. Keeping the queries shmem supports fast at that size is our job, not something you should be rationing captures around.

Total content size matters more than fact count: a store full of large tool outputs is heavier work than the same number of short conversational turns.

## Sharing & permissions

Projects can be shared between users on multi-user HTTP servers using unix-style group permissions.

- **Groups**: Named `owner/group-name`. The owner creates the group and invites members. Members must accept before gaining access.
- **Per-project permissions**: Each project has optional grants, each naming a group and permission level (`r` for read, `rw` for read-write).
- **Cross-user references**: Shared projects are accessed via `owner/project` syntax (e.g., `recall_memory(project="alice/my-app")`).
- **Backward compatible**: STDIO mode (single-user) has no permission checks. Projects without grants are owner-only.

See the [Reference](../reference/) docs for the full set of group and sharing tools.

## Security model

- **Data locality**: Everything stored on your machine (SQLite + JSON files). No cloud required.
- **File permissions**: Data files written with 0600, directories with 0700.
- **Auth on HTTP**: Bearer token auth with constant-time comparison. Per-user API keys for team setups.
- **Caller identity**: Server-side stamping from auth tokens on HTTP transports. Environment variables on STDIO.
- **Trust boundary**: Facts are trusted content — shmem is a personal/team tool where the writers are the users.
