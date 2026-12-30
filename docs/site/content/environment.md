# Environment variables

Consumed by both `shmem` and `shmem-mcp`.

## Project and data

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_DEFAULT_PROJECT` | Which project reads default to when no `.shmem/project` marker is found in cwd's walk-up. Set in `~/.shmem/.env` or your shell. The reserved value **`ALL`** means "do not auto-scope at all" and overrides a marker. It is uppercase because project names are lowercase-only, so `ALL` can never collide with a real project — unlike `global`, which is a perfectly valid project name. Replaces the deprecated `SHMEM_PROJECT` for the `shmem` CLI. | — |
| `SHMEM_DEFAULT_SCOPE` | **Deprecated** — set `SHMEM_DEFAULT_PROJECT=ALL` instead, so one variable answers "which project do reads default to". Still honoured, with a one-shot warning; removed two minor releases after v0.3.7. | — |
| `SHMEM_PROJECT` | **Deprecated for the `shmem` CLI** — prints a one-shot warning when consulted. Use `SHMEM_DEFAULT_PROJECT` (or a `.shmem/project` marker) instead. **Still the canonical config mechanism for `shmem-mcp`** — set per server instance in `.mcp.json`. | — |
| `SHMEM_ROOT` | Root data directory | `~/.shmem` |
| `CLAUDE_CONFIG_DIR` | Claude Code's config directory (Claude Code's own variable). `shmem install` writes hooks and the memory note there and imports transcripts from its `projects/`. | `~/.claude` |
| `CODEX_HOME` | Codex's home directory (Codex's own variable). `shmem install` writes hooks there and imports its `sessions/`. | `~/.codex` |
| `COPILOT_HOME` | GitHub Copilot CLI's configuration directory (Copilot CLI's own variable). `shmem install` writes its hooks, MCP entry and recall note there. | `~/.copilot` |
| `SHMEM_DB_PATH` | Explicit DB path (advanced, overrides project system) | — |
| `SHMEM_TREE_PATH` | **Deprecated** — renamed to `SHMEM_DB_PATH`. Still honoured, with a one-shot warning; removed two minor releases after v0.3.7. The old name predates the removal of the MTree page-file engine in v0.2.28: there is no tree, and the value names a directory holding a SQLite database. | — |
| `SHMEM_EMBED_MODEL` | Embedding model for the dense-embedding index (e.g. `potion-retrieval-32M` for POTION, `nomic-embed-text` for Ollama, `text-embedding-3-small` for OpenAI). Vectors are persisted and embedded incrementally. `off` turns embeddings off (keyword + temporal only). | `potion-retrieval-32M` with provider `potion` |
| `SHMEM_EMBED_PROVIDER` | Provider for the embedding index: `potion` (in-process, no API key, model downloaded once in the background), `ollama`, or `openai`. With `SHMEM_EMBED_MODEL` set to a POTION model and this unset, the provider is `potion`; with another model and this unset, the embedder falls back to `SHMEM_QA_PROVIDER` → `SHMEM_LLM_PROVIDER`, so set it when your QA/LLM provider has no embeddings API (`anthropic`, `bedrock`, `gemini`, …). `shmem admin status` reports the embedding index state on its `Embeds:` line. | `potion` when `SHMEM_EMBED_MODEL` is unset or names a POTION model; otherwise `SHMEM_QA_PROVIDER`, then `SHMEM_LLM_PROVIDER`, then `ollama` |
| `SHMEM_EMBED_WEIGHT` | Rank-fusion weight of the embedding ranking, against the keyword ranking's 0.4. | `0.2` for POTION, `0.4` for Ollama and OpenAI |
| `SHMEM_EMBED_DOWNLOAD` | `off` stops the background download of a missing POTION model, for machines that must not reach Hugging Face. Recall stays keyword-only until `shmem admin embed` fetches the model or it is placed under `GO_POTION_HOME`. | on |
| `GO_POTION_HOME` | Where POTION model files are cached. | the user cache directory's `go-potion` |
| `SHMEM_LOG_RETENTION` | How long the store keeps its log rows (the read, retrieval, hook-run and session records `shmem stats` and the status line summarize): a number of days, weeks or hours (`365d`, `12w`, `48h`), or `forever`. Older rows are pruned at most once a day, a little at a time as the store opens. Remove the setting to return to the default. `shmem config show` shows the value in effect. | `365d` |
| `SHMEM_STATUSLINE_COLOR` | `off` prints `shmem statusline` without colour (as does `NO_COLOR`). | on |

**Project resolution order** (used by all CLI commands and hooks):

1. `.shmem/project` marker file (walk-up from cwd; per-directory routing wins)
2. `SHMEM_DEFAULT_PROJECT`
3. `SHMEM_PROJECT` (deprecated for CLI; honored for one release with warning)
4. `default`

## LLM provider

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_PROVIDER` | Provider for **both** roles — QA synthesis and routing. The simplest way to configure shmem: one choice, both jobs. A role-specific variable below overrides it for that role. | auto-detect |
| `SHMEM_MODEL` | Model for **both** roles. Overridden per role by `SHMEM_QA_MODEL` / `SHMEM_LLM_MODEL`. | provider default |
| `SHMEM_LLM_PROVIDER` | Routing/summarization provider: `ollama`, `anthropic`, `bedrock`, `vertex`, `openai`, `gemini`, `openrouter`, `claude-cli`, `codex-cli`, or `mock` | `ollama` |
| `SHMEM_LLM_MODEL` | Routing model | `qwen2.5:1.5b` (ollama), `claude-haiku-5-5` (anthropic), `gpt-5.6-luna` (openai), `gemini-3.8-flash` (gemini) |
| `SHMEM_QA_PROVIDER` | Provider for `ask_memory` synthesis. `claude-cli` / `codex-cli` answer through a signed-in Claude Code (`claude -p`, Haiku unless `SHMEM_QA_MODEL` says otherwise) or Codex (`codex exec`) — no API key, but each answer uses the agent plan. If unset, falls back to `SHMEM_LLM_PROVIDER`, then auto-detects from available API keys (anthropic > openai > gemini > openrouter). On a machine signed in to a server that answers for its accounts, as the hosted service does, none of that is looked at: set this only to answer with your own LLM instead. With no key, `ask` adopts what `shmem install` would pick (an agent CLI sign-in, then the server it is signed in to, then a running Ollama) or fails with setup instructions. `shmem install` writes this so the resolved value is visible at the `.env` layer rather than only at runtime. | auto-detect |
| `SHMEM_QA_PROVIDER_DETECTED` | Written by shmem beside `SHMEM_QA_PROVIDER` when it found the provider itself. While the two match, and the provider isn't also set in your shell or an agent's MCP config, signing in to a server that answers for its accounts takes over; delete this line, or run `shmem install --provider <name>`, to keep the provider. | — |
| `SHMEM_QA_MODEL` | Override model for `ask_memory` synthesis. For `bedrock`, use a **cross-region inference-profile ID** (e.g. `us.anthropic.claude-haiku-5-5`, or the `eu.`/`jp.`/`au.`/`global.` prefix) — current Anthropic models on Bedrock reject their bare foundation-model ID on invoke. Leave unset to default to the Haiku 5.5 profile for your region; if your AWS account has no access to Haiku 5.5, shmem says so once and uses the Haiku 4.5 profile instead. For `vertex`, unset means Gemini (`gemini-3.8-flash`); set it to `claude` for shmem's default Claude, Haiku 5.5, served from the `global` location unless `SHMEM_VERTEX_LOCATION` says otherwise, which falls back the same way to Haiku 4.5 when your project or location doesn't serve it. `shmem install` writes `claude` when it finds Claude Code set up for Vertex. Falls back to `SHMEM_LLM_MODEL`, then to the provider's QA default — which for `openai` is `gpt-5.6-terra`, a tier above the `gpt-5.6-luna` routing default (synthesis reasons over up to 150K tokens of context; classification runs short structured prompts). | provider QA default |
| `SHMEM_SCAN_PROVIDER` | Provider for share scans and distillation (the share-rules evaluation behind nominations, and on a server the background scans it runs for every account with sharing on). If unset, the QA provider. | QA provider |
| `SHMEM_SCAN_MODEL` | Model for share scans and distillation, e.g. a cheaper model for a server's background scans. If unset, the QA model; when `SHMEM_SCAN_PROVIDER` names a different provider than QA, that provider's default instead. | QA model |
| `SHMEM_REPLAY_WORKERS` | On a server: how many windows of one account's history replay (`shmem share scan --since`) run at once. | 8 |
| `SHMEM_OLLAMA_URL` | Ollama server URL | `http://localhost:11434` |
| `SHMEM_AWS_REGION` | AWS region for the `bedrock` provider. Falls back to the AWS chain (`AWS_REGION` / profile region) if unset. | — |
| `SHMEM_AWS_AUTH_REFRESH` | Command run once before each Bedrock client build to refresh AWS credentials (e.g. an `aws sso login` wrapper). Runs per invocation — keep it fast and non-interactive. | — |
| `SHMEM_VERTEX_PROJECT` | GCP project ID for the `vertex` provider (Gemini and Claude on Vertex AI). Falls back to `GOOGLE_CLOUD_PROJECT`. Required when the provider is `vertex`. | — |
| `SHMEM_VERTEX_LOCATION` | Vertex region, e.g. `us-central1` (Gemini) or `us-east5` (Claude); `global` is accepted for models that support it. Falls back to `GOOGLE_CLOUD_LOCATION`. | `us-central1`; `global` when `SHMEM_QA_MODEL` / `SHMEM_LLM_MODEL` is `claude` |
| `SHMEM_OPENAI_BASE_URL` | Base URL for OpenAI-compatible APIs (Together AI, Groq, Fireworks) | `https://api.openai.com/v1` |
| `SHMEM_QA_MAX_FACTS` | Positive integer override for the per-call retrieval cap inside `ask_memory`. Wins over the default budget and over the caller-supplied `--max-facts`, and is used as given (`SHMEM_QA_SIZE_LIMIT` does not scale it). Invalid values are ignored (with a stderr warning): an explicit `--max-facts` is then used, otherwise the default budget. | unset (use caller arg or the default budget) |
| `SHMEM_QA_SIZE_LIMIT` | Fact size limit for `ask_memory`, as `chars[:mode[:budget_pct]]`, or `off`. Each retrieved fact is cut to at most `chars` bytes (characters, for ASCII text), always on a whole character, before it is sent to the answering model (the stored fact is unchanged), and the default fact budget (120) is scaled by `budget_pct` percent, so long tool output and file dumps don't crowd out other facts. `mode` is `rel` (keep the passages that best match the question), `head` (keep the start), or `headrel` (about a quarter from the start, the rest best-matching passages). Omitted parts keep their defaults, so `2000` means `2000:rel:200`. An explicit `--max-facts` and `SHMEM_QA_MAX_FACTS` are never scaled. Invalid values are ignored (with a stderr warning) and the default is used. | `4000:rel:200` |
| `SHMEM_QA_RECENCY_PRIOR` | Half-life of the lift `ask_memory` gives newer facts for a question about recent work ("what was the last …"): each match's score is multiplied by 1 + 2^(−age / half-life), ages measured from the question's time, and the lift is applied again after the reranker. A Go duration such as `6h` or `24h`, or `off`. Invalid values are ignored (with a stderr warning) and the default is used. | `6h` |
| `SHMEM_QA_RERANK` | The light reranker `ask_memory` runs before the fact budget is cut, as `n:bm25:prior_scale:len`, or `off`. The top `n` facts are rescored as their place in the fused ranking, 1/(1 + (rank − 1)/`prior_scale`), plus `bm25` times the BM25 of the question's words against the fact (with stored document frequencies, scaled to 0–1 across the `n`), minus `len` times the log of the fact's estimated tokens after the size limit (scaled the same way). No model is called. Invalid values are ignored (with a stderr warning) and the default is used. | `300:0.5:150:0.25` |
| `SHMEM_QA_IDENT_LINKS` | Identifier links in `ask_memory`, as `seeds:max_df:alpha:cap`, `on` (`20:20:0.25:20`), or `off`. Each of the top `seeds` facts that matched the question passes `alpha` times its rank score to every fact that shares an identifier with it (a path, a commit hash, a `#123` pull request or issue number, a `snake_case` or `camelCase` name) found in at least 2 and at most `max_df` facts (at most 64); at most `cap` facts enter the budget this way, and they push the lowest-scored out. Invalid values are ignored (with a stderr warning) and the default is used. | `off` |
| `SHMEM_QA_SESSION_LINKS` | Same-session links in `ask_memory`'s link stage, as a span from 1 to 100, `on` (a span of 10), or `off` (or `0`). Each of the top facts that has a `session_id` also passes `alpha` times its rank score to the facts of its own session within `span` places of it in capture order (timestamp, then arrival), under the same `cap`; a fact linked both by identifier and by session gets the share once. What a tool capture or harness text receives through a session link is scaled down as recall scales its own score; what it receives through an identifier link is not, and a fact linked both ways gets the identifier's unscaled share. They run with or without identifier links, at `SHMEM_QA_IDENT_LINKS`' `seeds`, `alpha` and `cap` when it sets them and at 20, 0.25 and 20 when it is off. Invalid values are ignored (with a stderr warning) and the default is used. | `10` |
| `SHMEM_QA_PARENT_LINKS` | Parent links in `ask_memory`'s link stage, `on` or `off`. Each of the top facts that has a place in its session's message tree (a captured fact with a `session_id` and a message id) also passes `alpha` times its rank score to its parent there (the prompt a reply answers, the tool call a result came from) and to up to 3 of its children, under the same `cap`; a fact linked more than one way gets the share once. What a tool capture or harness text receives through a parent link is scaled down as through a session link. They run with or without identifier links, as session links do. Invalid values are ignored (with a stderr warning) and the default is used. | `off` |
| `SHMEM_QA_FOLD_REPEATS` | `off` stops `ask_memory` from folding exact repeats before the fact budget fills: facts whose text is the same after case-folding and collapsing whitespace, captured within 10 minutes of each other. The newest copy is kept; copies further apart in time are all kept. | on |
| `SHMEM_QA_MODEL_RANKING` | `on` turns on `ask_memory`'s model ranking: query expansion and a Claude Haiku 5.5 reranker (`claude-haiku-5-5` on the Anthropic API), which cost a model call or more per question and add seconds to each answer. Needs an Anthropic API key (`SHMEM_QA_MODEL_RANKING_KEY`, else `SHMEM_ANTHROPIC_KEY` or `ANTHROPIC_API_KEY`); with none it stays off, with a stderr warning. The settings below are read only when this is `on`. | `off` |
| `SHMEM_QA_MODEL_RERANK` | The model reranker, as `n:chars:chunk:lift`, or `off`. After the light reranker, Haiku grades each of the top `n` facts 0 to 3 for the question, seeing each fact's first `chars` characters, `chunk` facts per call with the calls in parallel; each grade point lifts a fact `lift` places in the light reranker's order. If any call fails, gives no readable grades, or runs past `SHMEM_QA_MODEL_RANKING_TIMEOUT`, the light reranker's order is kept. Recall still runs at least `n` deep, so when `n` is larger than the light reranker's, a failed call can answer from a slightly different pool than with this stage off. Invalid values are ignored (with a stderr warning) and the default is used. | `300:500:100:100` |
| `SHMEM_QA_QUERY_EXPANSION` | Query expansion, as `weight[:max]`, or `off`. Before recall, Haiku rewrites the question into up to 5 short search queries (at most `max`, if given); recall runs for each, and the rankings are fused with the question's by reciprocal rank, each rewrite's at `weight` against the question's 1. A failed or late call searches the question alone. Invalid values are ignored (with a stderr warning) and the default is used. | `0.25` |
| `SHMEM_QA_MODEL_RANKING_TIMEOUT` | How long `ask_memory` waits for the model ranking stages' calls, both together, before going on without the rest: the reranker gets what the rewrites left, and a stage still running when its share ends is left out. Searching between the stages is not counted. Keep it well under a remote client's 30-second request timeout, so the answer still fits. A Go duration such as `15s`. | `15s` |
| `SHMEM_QA_MODEL_RANKING_KEY` | Anthropic API key for model ranking alone, for example to bill it apart from synthesis. Unset, `SHMEM_ANTHROPIC_KEY`, then `ANTHROPIC_API_KEY`. Not needed while model ranking is off. | unset |
| `SHMEM_QA_MAX_TOKENS` | Output-token limit for `ask_memory` answers. An answer that reaches it ends with an `[answer truncated …]` note. Lower it if a local OpenAI-compatible server rejects the request because prompt plus limit exceed its context; raise it for very long answers. Invalid values are ignored (with a stderr warning). | 8192 |
| `SHMEM_NO_MODEL_PROBE` | Set to any non-empty value to disable the live model-list lookup. shmem otherwise asks the provider what it serves in order to name replacements when a configured model is dead, and to verify the model in `shmem admin status` / `shmem config show`. Set this in offline or egress-restricted environments. | unset (probing on) |
| `SHMEM_VERBOSE` | Set to any non-empty value to surface the per-`ask_memory` routing decision (question type, `default` or `self`; chosen max_facts, size limit, and ranking settings) on stderr. Useful for debugging "why didn't shmem cite anything for X?". | unset |
| `SHMEM_QUIET` | Set to any non-empty value to silence **all** `shmem: warning [...]` diagnostics on stderr. These warnings are how shmem reports provider fallbacks, deprecated variables, and retrieval surprises — so quieting them trades noise for the chance of missing a real problem. Scripts parsing `--json` do not need it; warnings go to stderr, never stdout. | unset |

## API keys (put in `~/.shmem/.env`, not `.mcp.json`)

| Variable | Description |
|----------|-------------|
| `ANTHROPIC_API_KEY` / `SHMEM_ANTHROPIC_KEY` | Anthropic key (second form avoids collisions with other tools) |
| `OPENAI_API_KEY` / `SHMEM_OPENAI_API_KEY` | OpenAI key |
| `GEMINI_API_KEY` / `SHMEM_GEMINI_API_KEY` | Google Gemini key |
| `OPENROUTER_API_KEY` / `SHMEM_OPENROUTER_API_KEY` | OpenRouter key |
| Amazon Bedrock (`bedrock`) | No shmem key — uses the standard AWS credential chain (env vars, shared profile, **SSO**, assumed role, IMDS). Run `aws sso login` and select the profile via `AWS_PROFILE`; or set `AWS_BEARER_TOKEN_BEDROCK`. Set the region with `SHMEM_AWS_REGION`/`AWS_REGION`. |
| Google Vertex AI (`vertex`) | No shmem key — uses Google Application Default Credentials (`GOOGLE_APPLICATION_CREDENTIALS` service-account key, `gcloud auth application-default login`, or GCE/GKE workload identity). Set `SHMEM_VERTEX_PROJECT` and `SHMEM_VERTEX_LOCATION`. The model name selects the family: `gemini-*` or `claude-*`. |

## Caller identity and HTTP auth

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_CALLER_USER` | Caller user identity (stamped on facts) | — |
| `SHMEM_CALLER_AGENT` | Caller agent label. Set it per tool (an MCP server's `env` block, a hook's `--caller-agent`), not in `~/.shmem/.env`. When unset, the CLI uses the agent running it or `cli`, and the MCP server uses the client's name from the MCP handshake. | detected |
| `SHMEM_API_KEY` | Deprecated: one shared bearer token for HTTP transports, every caller getting `SHMEM_CALLER_USER`'s identity. Use a one-entry `keys.json` | — |
| `SHMEM_ALLOW_HTTP_REMOTE` | Set to `1` to let a token go to a plain-http remote that isn't on this machine, such as a server on a private network without TLS. The token, and the memory synced with it, then crosses that network unencrypted | off (https required except on loopback) |
| `SHMEM_OAUTH_ISSUER` | OIDC issuer URL; enables per-user OAuth login on HTTP transports | — |
| `SHMEM_SERVER_DOMAIN` | The server's public host (`shmem.example.com`, or `http://localhost:8705` for local testing); MCP is at `<host>/mcp`, and shared facts' links at `<host>/f/<id>` (without it, `share_show` gives no links). Required with an issuer | — |
| `SHMEM_PERMALINK_BASE` | Where shared facts' links point instead: the origin of a web app that opens them (`https://app.example.com`), as `<base>/f/<id>`. The server then answers no `/f/<id>` itself. See [The HTTP API](transports.md#the-http-api) | the server's host |
| `SHMEM_API_ALLOWED_ORIGINS` | Comma-separated origins of web apps whose pages may call the HTTP API (`/v1`) from a browser, with a bearer token. Unset, none may | — |
| `SHMEM_SHUTDOWN_DRAIN` | On an HTTP server: how long SIGTERM or Ctrl-C keeps the server serving, with `/ready` failing, before it stops accepting connections, as a Go duration; `0` for none. Drain plus `SHMEM_SHUTDOWN_TIMEOUT` should stay under the time your orchestrator waits before killing the process | `5s` |
| `SHMEM_RANK_BUILDS` | On `shmem-mcp`: how many stores may build their ranking index in the background at once (a store from an older version, or a large import). `0` turns this server's builds off: old facts of the stores it holds then wait for [`shmem admin index-build`](cli-admin.md#shmem-admin-index-build) (or a local CLI write, whose detached build doesn't read this setting), while new facts are still indexed. Session tracking of a store's older facts then advances only a batch each time the server opens the store | `1` |
| `SHMEM_SHUTDOWN_TIMEOUT` | On an HTTP server: after the drain, how long in-flight requests get to finish before the rest are closed, as a Go duration (`10s`, `1m`) | `20s` |
| `SHMEM_INSTALL_URL` | Where the server's empty-account answer tells people to install shmem | `https://shmem.secondmoment.ai/docs/latest/install/` |
| `SHMEM_AUTH_ACCESS_NOTE` | One line of plain text `shmem login` shows under the sign-in link and in place of an identity-provider error, such as how to get access to this server. Unset shows nothing | — |
| `SHMEM_LOGIN` | Client side: `1` has `shmem install`, and so the install script, also sign the machine in to a shmem account, like `--login` | — |
| `SHMEM_LOGIN_SERVER` | Client side: the server `shmem login` signs in to on a machine that has never signed in, for installers that point a company's machines at its own server | hosted |
| `SHMEM_OAUTH_ALLOWED_DOMAINS` | Comma-separated email domains allowed to sign in over OIDC; unset or `*` allows any verified email the issuer vouches for | — |
| `SHMEM_AUTH_DISPLAY_NAME` | The server's name as `shmem login` and the sign-in code page show it | the server's host |
| `SHMEM_AUTH_ANSWERS` | `1` when this server answers its accounts' questions with its own LLM. `/auth/cli` publishes it as `answers`, and a machine that signs in then sends its questions here, needing no API key, unless its owner chose an LLM. Every such question runs on the server's LLM, at its operator's cost | off |
| `SHMEM_AUTH_CONNECTOR_URL` | The Claude app connector address for this server's accounts, which `shmem login` offers after signing in | — |
| `SHMEM_AUTH_ACCOUNT_SERVICE` | For an operator who runs several servers: the `https` URL of the service that knows which server each account lives on. The server publishes it in `/auth/cli` as `account_service`, and `shmem login` signs in through it. See [Account service](transports.md#account-service). A value that isn't a plain `https` URL (`http` only on a loopback host) turns OIDC sign-in off, as any invalid OIDC setting does: the server logs why and `/ready` answers 503 | — |
| `SHMEM_AUTH_CALLBACK_REGISTERED` | `1` when the provider's own CLI client lists `/auth/callback` as a redirect URI, so browserless sign-in can use the code page; without it (or the metadata document), a machine no browser can reach can't sign in. Not needed with the client metadata document, which lists it | off |

## Incognito mode

Set `SHMEM_INCOGNITO=1` to suppress all hook writes for the duration of a session. Useful for benchmark runs, demos, or any time you want to use shmem tools without the conversation being captured.

```bash
SHMEM_INCOGNITO=1 shmem ask "what was the last thing we worked on?"
```

When set, `shmem hook` subcommands return immediately without writing. `shmem ask`, `shmem query`, and MCP reads are unaffected — reads always work. Only writes are suppressed.

## Scoped mode

By default shmem captures every agent session on the machine. In scoped mode it captures only the projects you add. Install with `shmem install --scoped`, or through the install script:

```bash
curl -fsSL https://shmem.secondmoment.ai/docs/install.sh | SHMEM_SCOPED=1 sh
```

A scoped install imports nothing. The capture hooks are installed as usual, and save nothing until you run `shmem init` in a project. That adds the project and its folder to a list, `scope.json` under `~/.shmem`, and from then on sessions in that folder, its subfolders and its git worktrees are saved. The memory tools and `shmem add` follow the same list.

`shmem init` doesn't import the project's history. To add it, from every agent that has any:

```bash
shmem import
```

In scoped mode an import takes only sessions that ran in a project on the list, files them under that project, and refuses a `--dir` or `--project` that isn't on it.

The list is your own: a `.shmem/project` file committed to a repository names the project, and doesn't turn capture on. Cloning such a repository captures nothing until you run `shmem init` in it.

`scope.json` stores folders relative to your home directory, so it can be copied to another machine or kept with your dotfiles. A machine that has a list is in scoped mode, and `shmem install` there imports nothing. Once a machine is in scoped mode it stays in it: if the list goes missing or can't be read, nothing is captured. The mode itself is each machine's own, kept outside the list, so `shmem admin scope everywhere` on one machine doesn't change another that shares the list.

A folder belongs to one project: running `shmem init <name>` in a folder that is already listed moves it to that name. In a git worktree, `shmem init` adds the main checkout, and names the project after it.

### Sync in scoped mode

Once the machine is signed in (`shmem login`), the list also says what syncs, in both directions:

- Only the projects on the list upload. Memory in any other project, and memory saved outside a project, stays on the machine. `shmem push --all` leaves it out even when the project is named.
- Only the projects on the list download. A machine whose list is empty when it signs in downloads nothing, and names the projects the account holds.
- `shmem login` shows the listed projects that have memory here and syncs them all unless you pick otherwise. With no terminal to ask on (an agent or a script), they sync without a question, since adding each one was the choice. `--sync all` means every listed project.
- `shmem init` on a signed-in machine downloads what the account has in that project and uploads what the machine already holds in it.
- To capture a listed project without syncing it, leave it out at login's question, or run `shmem admin project unsync <name>`, which takes it off the account and keeps it on this machine.

- `shmem pull --project <name>` and `shmem admin project sync <name>` refuse a project that isn't on the list.
- If the list can't be read, sync waits: nothing uploads or downloads until it is back, and then it carries on from where it stopped.
- Deleting a memory on another machine still deletes this machine's copy, whatever project it is in.

Leaving scoped mode on a signed-in machine (`shmem admin scope everywhere`) doesn't upload what the list kept here: projects with memory that were off the list are marked local-only, and named, and `shmem admin project sync <name>` syncs the ones you choose. It does download what the account holds in the projects this machine had left out.

So a machine set up in scoped mode with one project on its list (an agent in a cloud sandbox, say, whose setup script writes `scope.json` before signing in) gets that project's memory and nothing else from the account. The list is per machine: another machine on the same account in the default mode still syncs every project.

```bash
shmem admin scope                 # the mode and the list
shmem admin scope remove <name>   # stop capturing a project
shmem admin scope everywhere      # leave scoped mode; the list is kept
shmem admin scope projects        # turn scoped mode on
```

## Telemetry

**shmem sends no usage data unless you turn it on.** It is off by default, and nothing below happens until you opt in.

shmem asks once. The first `shmem ask` you run in a terminal that answers ends with the question (default no), and your agent asks too: once per machine, after an `ask_memory` answer, it is told to put the question to you and record your explicit answer with the `set_telemetry` tool. Whichever answer comes first is kept, and a no is remembered, so you aren't asked again. Nothing asks during install.

```bash
shmem admin telemetry        # show what's on
shmem admin telemetry on     # opt in — persistent, writes ~/.shmem/telemetry
shmem admin telemetry off    # opt out, and silence the update check too
```

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_TELEMETRY` | `on` enables usage reporting; `off` disables it *and* the update check | unset — usage reporting off, update check on |
| `SHMEM_TELEMETRY_URL` | Collector URL. Point it at your own endpoint, or anywhere, to keep reports inside your network | `https://shmem.secondmoment.ai/v1/ping` |

The environment variable takes precedence over the persistent setting.

There are three states, not two, because the update check and the usage heartbeat disclose very different things:

| Setting | Usage reporting | Update check |
|---------|-----------------|--------------|
| unset (default) | off | on |
| `on` | on | on |
| `declined` (a no to the question) | off | on |
| `off` | off | off |

Leaving it unset sends nothing about you or your store. Setting it to `off` additionally stops the [update check](#update-check), on the reading that someone who says "off" means no network calls at all.

Reports go to `shmem.secondmoment.ai`, the same host shmem already syncs with. There is no third-party analytics vendor in the path, and no key baked into the binary — a build from source behaves exactly like the released one, which you can verify by reading `internal/telemetry` in the source.

Usage reporting is also suppressed when a CI environment is detected (`CI`, `GITHUB_ACTIONS`, `GITLAB_CI`, `BUILDKITE`, `CIRCLECI`, `TRAVIS`, `TEAMCITY_VERSION`, or `JENKINS_URL` set to anything other than `false` or `0`). Ephemeral runners would otherwise register as new installs, since the anonymous ID derives from the machine's hostname.

Once on, two kinds of event are sent:

**Heartbeat** (at most once per ~20h, from either `shmem` or `shmem-mcp` — whichever you run): a hashed anonymous machine ID, shmem version, OS/arch, fact count, rolling 7-day activity counts (recalls / asks / inserts, distinct callers), active weeks, the configured QA provider/model, and a hashed project name (for cardinality only). The last-sent timestamp lives at `~/.shmem/.last_heartbeat`.

**Activation milestones** (at most once each, ever): a hashed anonymous machine ID, shmem version, OS/arch, and which milestone was reached — `installed` (first run of any command), `configured` (`shmem install` finished), `imported` (an import first stored facts), and `first_read` (a successful `ask` or `query`). These record whether setup actually completed; the heartbeat alone cannot, because it only starts once `shmem-mcp` is running. Fired milestones are recorded in `~/.shmem/.activation`, which may be deleted safely.

**What is never sent**: fact content, queries, answers, project names in the clear, API keys, or any personal identity. Sends are best-effort with a 3-second timeout and never block a command.

## Update check

shmem checks at most once per ~20 hours whether a newer release exists, and prints a small notice on stderr when the running binary is behind. **The check sends no identifier of any kind** — no machine ID, no auth, no statistics — which is why it is on by default while the heartbeat above is not. It runs in a background goroutine after the command finishes, so it never adds latency.

It asks two places at once for the latest release of the [tap repository](https://github.com/second-moment-ai/homebrew-tap/releases), and believes the newer answer: `https://shmem.secondmoment.ai/v1/latest`, and GitHub directly — the `releases/latest` redirect on github.com, then the public Releases API if that fails. (The redirect draws on none of the API's 60-requests-an-hour allowance, which is per IP address and shared by everyone behind it.) `shmem upgrade` looks it up the same way. If you have opted in to usage reporting, the heartbeat response carries the same answer, so an opted-in machine makes one network call a day rather than two.

**What the check reveals.** Like any web request, it reveals the address it comes from, and its User-Agent names the shmem version, OS and architecture — `shmem/v0.3.47 (darwin/arm64)`, for example. shmem's hosted service counts these requests as a rough measure of how many installations are active. It does so with a one-way keyed hash of address and User-Agent, so repeat checks from one place count once; raw addresses stay in the server's access log, which is kept for 30 days, and are not sent anywhere else.

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_NO_UPDATE_CHECK` | Set to any value to disable the update-check nag, leaving everything else alone | unset |
| `SHMEM_UPDATE_CHECK_URL` | The first-party half of the check. Point it at your own `shmem-mcp` server, which answers the same path, in place of ours; GitHub is still asked too | `https://shmem.secondmoment.ai/v1/latest` |

The check is also suppressed when:
- `SHMEM_TELEMETRY=off` is set, or `shmem admin telemetry off` was run (master kill switch)
- running under CI
- the binary is a development build (`shmem --version` shows `dev`)
- the command is `init`, `install`, `hook`, `docs`, `version`, `help`, or `upgrade`

The same switches apply to `shmem-mcp` running over HTTP: its `/v1/ping` endpoint answers heartbeats with the latest release, and `GET /v1/latest` answers update checks with it, looked up on GitHub at most once an hour. With `SHMEM_NO_UPDATE_CHECK` set or telemetry off, the server makes no such lookup: `/v1/ping` answers without a version, and `/v1/latest` answers 503 so clients fall back to GitHub.

When stderr is a terminal, a behind binary gets the full notice. When it is a pipe — which is every agent-mediated invocation — a single compact line is printed instead, at most once per 24 hours, so an agent driving shmem learns an upgrade exists without scripts drowning in repeats.

State (last-check timestamp, cached latest version, and any notices) lives at `~/.shmem/.update-check.json` and may be deleted safely at any time. When you upgrade, the next invocation refreshes the cache automatically.

### Notices

The answer from `/v1/latest` can carry short notices from whoever runs that server: a release with a known bug, or a step to take after upgrading. GitHub's answer never carries any. shmem shows only the notices that apply to its own version, each as one line starting `shmem notice:`:

- on stderr, by the same commands that show the upgrade notice: an `info` notice once, a `warning` or `critical` one once a day while it applies
- appended to `ask_memory` and `recall_memory` results for a local caller, sharing that once-a-day limit, since that is where an agent is most likely to see one
- in `shmem admin status` and `get_stats`, every time

A notice's text is cut to 280 characters and flattened to one line of plain text. Its link is kept only when it is `https` on the host that served it. A notice the server has not confirmed in seven days stops showing. The switches above turn notices off along with the rest of the check; there is no separate switch.

A `shmem-mcp` server sends the notices listed in the file `SHMEM_NOTICES_FILE` names: a JSON array, re-read whenever the file changes, so it can be edited in place without a restart. If an edit doesn't parse, the server keeps serving the last list that did and logs why.

```json
[
  {
    "id": "2026-12-mcp-swap",
    "severity": "critical",
    "affects": "<v0.3.59",
    "text": "Agent sessions open across an upgrade lose shmem's tools. Upgrade, then restart them.",
    "url": "https://shmem.secondmoment.ai/docs/latest/environment/#after-an-upgrade",
    "expires": "2027-02-01T00:00:00Z"
  }
]
```

`id` (required) is lowercase letters, digits, `.`, `_` and `-`, at most 64 characters. A client remembers which IDs it has shown, so give a new notice a new ID. `severity` is `info` (the default), `warning` or `critical`. `affects` lists version comparisons that must all hold, separated by spaces (`<v0.3.59`, `>=v0.3.50 <v0.3.59`); leave it out to reach every version. `text` (required) is the message. `url` and `expires` are optional. A response carries at most five notices.

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_NOTICES_FILE` | On a `shmem-mcp` server: the notices file `GET /v1/latest` serves | unset (no notices) |

## After an upgrade

An agent's `shmem-mcp` keeps running the binary it started with. At its next request after an upgrade it restarts itself on the new binary, in place, without the agent noticing.

Servers from releases before v0.3.59 can't do that under Claude Code, which keeps a request open for the whole session, and they refuse the store once the new CLI has migrated it. So the first `shmem` command after an upgrade from one of those releases (usually a capture hook) stops the Claude Code `shmem-mcp` servers that started before the new binary was installed. Claude Code starts a fresh one at that session's next shmem call. Servers launched by other agents, and HTTP servers, are left alone. `shmem admin status` reports how many it restarted, for a day afterwards.

The first `shmem` command also brings the text `shmem install` wrote for your agents up to date, when the new version changed it: the "Memory (shmem)" section in `CLAUDE.md`, `AGENTS.md`, `GEMINI.md` or `copilot-instructions.md`, OpenCode's `shmem.md`, and Muse's connector files. `shmem upgrade` runs that command for you.

- Only text that is already there is updated. A section or file you removed stays removed, and the rest of the file is left as it is, including what you added below the section.
- Edits you made inside shmem's section or files are replaced. If you changed the section's last line, shmem can't tell where its text ends, and replaces everything up to the next `#` or `##` heading.
- Every version it replaces is kept in `~/.shmem/replaced/`, and shmem names the files when it tells you about the update.
- Muse's capture job and hook belong to Muse, so shmem can't update them. When their setup steps change, it says so; have your Muse agent run `shmem install --for muse` and follow the steps it prints.
- Only agents wired to the store the command uses are touched, so a shmem run with another `SHMEM_ROOT` leaves them alone.
- shmem says which agents it updated the next time you run it yourself. If a file can't be written, as in an agent's sandboxed shell, it tries again on the next run.

Hooks and MCP entries don't change; re-run `shmem install` for those. Install updates the text the same way, and also adds a section or file that is missing and replaces a "Memory (shmem)" section from before sections carried a version marker.

| Variable | Description | Default |
|----------|-------------|---------|
| `SHMEM_NO_STALE_RESTART` | Set to any value to leave old servers running after an upgrade. Restart the agent sessions yourself instead | unset |
