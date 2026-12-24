# LLM providers

shmem uses models for two jobs:

1. **Answer synthesis.** `shmem ask` and the `ask_memory` MCP tool run a question-answering (QA) pipeline: shmem finds the relevant facts, then a language model writes an answer grounded in those facts. This model is the *reader model*. It comes from an *LLM provider*: a service or program that runs a language model for shmem.
2. **Embeddings for semantic search.** An *embedding* is a list of numbers that represents the meaning of a text. shmem stores one embedding per fact. Recall, `shmem query`, and `ask` compare these embeddings with the question's embedding, so they can find facts that use different words from the question. The model that makes embeddings is the *embedder*.

Capture and keyword search need no model: shmem saves memories and finds them by keyword with no provider configured.

The two jobs are configured separately. By default, the reader model comes from the provider that `shmem install` finds, and the embedder is POTION, which shmem runs itself (see [Embeddings use POTION by default](#embeddings-use-potion-by-default)).

## How shmem chooses a provider

There are two kinds of LLM provider:

- A **model provider** runs the model on its own servers. You reach it with an API key, or through a signed-in Claude Code or Codex CLI.
- A **local provider** runs the model on your own hardware. shmem supports [Ollama](https://ollama.com) for this.

`shmem install` chooses the provider that writes answers. It checks the sources below in order, takes the first one it finds, records it in `~/.shmem/.env`, and names it on its `✓ answers via …` line:

1. an existing `SHMEM_QA_PROVIDER` setting
2. an API key in your environment: `ANTHROPIC_API_KEY`, `OPENAI_API_KEY`, `GEMINI_API_KEY`, `OPENROUTER_API_KEY` (or `SHMEM_ANTHROPIC_KEY`, `SHMEM_OPENAI_API_KEY`, `SHMEM_GEMINI_API_KEY`, `SHMEM_OPENROUTER_API_KEY`)
3. Claude Code's own cloud settings: `CLAUDE_CODE_USE_BEDROCK=1` → Bedrock, `CLAUDE_CODE_USE_VERTEX=1` with `ANTHROPIC_VERTEX_PROJECT_ID` → Claude on Vertex AI
4. a signed-in Claude Code or Codex CLI, used headlessly (see [Answer through Claude Code or Codex](#answer-through-claude-code-or-codex))
5. only when none of the above exists and this machine doesn't sync with a hosted server: a running Ollama with a model pulled (see [Run models locally with Ollama](#run-models-locally-with-ollama))

If install finds none of these and a [hosted remote](../hosted-setup/) is configured, it prints `✓ answers through your remote (no LLM on this machine)`. If it finds none and there is no hosted remote, it prints the note below in place of the `✓ answers via …` line, and `shmem ask` shows the same note until you add a provider.

After you add one, you don't need to run install again. An API key in `~/.shmem/.env` is used on the next `ask`: shmem detects it each time and prints `warning [provider]: no SHMEM_QA_PROVIDER set; auto-detected …` (set `SHMEM_QA_PROVIDER` to make it explicit). With no key and no hosted remote, `shmem ask` (and the `ask_memory` MCP tool) checks sources 3 to 5 and saves the first one it finds to `~/.shmem/.env`.

```
shmem needs an LLM to answer questions, and found none on this machine.
Memories are saved either way; answers start working once you add one:

  - an API key: add ANTHROPIC_API_KEY=... (or OPENAI_API_KEY,
    GEMINI_API_KEY, OPENROUTER_API_KEY) to ~/.shmem/.env
  - or sign in to Claude Code or Codex, and shmem will answer through it
  - or, to keep everything on this machine, a local model: install Ollama
    and run `ollama pull qwen2.5:1.5b`. On most laptops its answers are slow
    and noticeably worse than the options above.

shmem picks it up the next time you ask.
```

With no API key or agent sign-in but a [hosted remote](../hosted-setup/) configured, `shmem ask` (and the `ask_memory` MCP tool) answers through the hosted server's QA instead of a local Ollama.

To choose the answer provider yourself, run `shmem install --provider <name>`, or set `SHMEM_QA_PROVIDER` in `~/.shmem/.env`.

## Use a model provider

On most hardware, a model provider gives better and faster answers than a local Ollama model (see [Run models locally with Ollama](#run-models-locally-with-ollama)). It needs network access, and each question sends the retrieved facts to that provider.

### Answer with an API key

**anthropic** uses Anthropic's Claude models; shmem's default Anthropic reader model is Claude Haiku 5.5. The [benchmarks](../benchmarks/) page compares answer quality across models. Get a key at [console.anthropic.com](https://console.anthropic.com) and add `ANTHROPIC_API_KEY=sk-ant-...` to `~/.shmem/.env`.

**openai** uses the OpenAI API, or any OpenAI-compatible service (Together AI, Groq, Fireworks). Set `SHMEM_OPENAI_BASE_URL` for hosts other than OpenAI:

```bash
# OpenAI directly
SHMEM_QA_PROVIDER=openai SHMEM_QA_MODEL=gpt-5.6-terra

# Together AI (open-weight models)
SHMEM_QA_PROVIDER=openai SHMEM_OPENAI_BASE_URL=https://api.together.xyz/v1 \
  OPENAI_API_KEY=$TOGETHER_API_KEY SHMEM_QA_MODEL=meta-llama/Llama-4-Maverick-17B-128E-Instruct-FP8
```

**gemini** uses the Google Gemini API. It needs an API key from [aistudio.google.com](https://aistudio.google.com).

**openrouter**, **bedrock**, and **vertex** are also supported. `shmem install` tries API keys in the order Anthropic, OpenAI, Gemini, OpenRouter, so it selects `openrouter` only when it finds `OPENROUTER_API_KEY` and no Anthropic, OpenAI, or Gemini key, and `bedrock` or `vertex` from Claude Code's cloud settings (items 2 and 3 in [How shmem chooses a provider](#how-shmem-chooses-a-provider)). [Environment variables](../environment/) lists the settings each one needs.

### Answer through Claude Code or Codex

**claude-cli** and **codex-cli** need no API key. shmem asks your signed-in Claude Code (`claude -p`, Haiku by default) or Codex (`codex exec`) in headless mode, so the question isn't itself captured. For `claude -p`, shmem turns off the agent's hooks, MCP servers, and tools. For `codex exec`, it turns off hooks and shmem's own MCP server, and runs Codex in a read-only sandbox. Each answer counts against your Claude Code or Codex plan and takes a few seconds; a provider reached with an API key answers faster. `shmem install` picks one of these only when it finds no API key and no Claude Code cloud setting, and names it on its `✓ answers via …` line.

These providers need network access from the command running shmem. Inside a Codex command sandbox that marks its network as off (`CODEX_SANDBOX_NETWORK_DISABLED=1`), shmem still calls the agent CLI, since a sandbox with a network allowlist can reach the agent's service. If the call fails with a network error, `shmem ask` reports that the sandbox may be blocking the network. Run the question from a regular terminal outside that session, or add an API key to `~/.shmem/.env` and run `shmem install --provider openai` (or `anthropic`, `gemini`, `openrouter`) in an environment with network access. An API key does not bypass sandbox network restrictions. Installation warns that answers may fail when it selects or keeps an agent-CLI provider in that sandbox.

### Set the reader model

To choose the provider and model that write answers:

1. Put the provider's key in `~/.shmem/.env`, or sign in to Claude Code or Codex.
2. Run `shmem install --provider <name>`, or set `SHMEM_QA_PROVIDER=<name>` in `~/.shmem/.env`.
3. Optional: set `SHMEM_QA_MODEL` to pick a model. Unset, shmem uses the provider's default reader model.

For example:

```bash
SHMEM_QA_PROVIDER=anthropic
SHMEM_QA_MODEL=claude-haiku-5-5
```

When `SHMEM_QA_PROVIDER` is unset, the reader model's provider falls back to `SHMEM_PROVIDER`, then to `SHMEM_LLM_PROVIDER`; `SHMEM_QA_MODEL` falls back to `SHMEM_MODEL`, then to `SHMEM_LLM_MODEL`. `shmem install` also writes the chosen provider to `SHMEM_LLM_PROVIDER` unless it is already set. [Environment variables](../environment/) lists what else `SHMEM_LLM_PROVIDER` and `SHMEM_LLM_MODEL` set, and each provider's default models.

### Embeddings use POTION by default

Choosing a model provider for answers doesn't change the embedder. With no embedding settings, shmem embeds with POTION (`potion-retrieval-32M`), whatever provider writes your answers. POTION is a small embedding model that shmem runs inside its own process, in pure Go. POTION needs no Ollama, no daemon, and no API key, and it uses no network at query time. shmem downloads its model files (about 125 MB) from Hugging Face once and caches them in the `go-potion` folder of your user cache directory (`~/Library/Caches/go-potion` on macOS, `~/.cache/go-potion` on Linux). Set `GO_POTION_HOME` to use another folder.

You need embedding settings only to use a different embedder, to turn embeddings off, or to run shmem as an HTTP server (see [Check and change the embedder](#check-and-change-the-embedder)).

### Re-embed your facts after changing the embedder

shmem stores embeddings per model. After you change the embedder, shmem re-embeds facts gradually during recalls (at most 0.5 s per recall). To re-embed all facts at once, run:

```bash
shmem admin embed
```

### Embed with a cloud provider

Of the model providers, only OpenAI (and OpenAI-compatible services) can make embeddings for shmem. Anthropic, Gemini, Bedrock, and the Claude Code and Codex CLIs have no embeddings API that shmem uses.

To embed with OpenAI:

1. Set an API key: `SHMEM_OPENAI_API_KEY` or `OPENAI_API_KEY`. The OpenAI embedder does not start without one.
2. Set `SHMEM_EMBED_PROVIDER=openai`.
3. Set `SHMEM_EMBED_MODEL` to an embedding model, for example `text-embedding-3-small`.
4. Optional: set `SHMEM_OPENAI_BASE_URL` to use any OpenAI-compatible embeddings endpoint.
   **Caution:** do not set `SHMEM_OPENAI_BASE_URL` if Ollama answers your questions. shmem also sends Ollama's answer requests to that URL. This is a known bug.
5. Re-embed your existing facts (see [Re-embed your facts after changing the embedder](#re-embed-your-facts-after-changing-the-embedder)).

```bash
SHMEM_EMBED_PROVIDER=openai
SHMEM_EMBED_MODEL=text-embedding-3-small
OPENAI_API_KEY=sk-...
```

Set both `SHMEM_EMBED_PROVIDER` and `SHMEM_EMBED_MODEL`. With only the provider set, embeddings are off, because shmem has no default model for `openai` or `ollama`.

## Run models locally with Ollama

[Ollama](https://ollama.com) runs open-weight models on your own hardware. Ollama charges nothing per question, and the reader model runs on your machine, so answering a question sends no facts to a model provider.

Answer quality and speed depend on your hardware and on the model you choose with `SHMEM_QA_MODEL`. A GPU with enough memory to run a larger model narrows the gap to the model providers above. The [benchmarks](../benchmarks/) page shows how much the reader model changes answer quality.

**Warning:** on most laptops and commodity hardware, the models small enough to run there answer significantly slower and worse than a model provider.

### Set up Ollama to answer questions

1. Install Ollama from [ollama.com/download](https://ollama.com/download), or on Linux run:

   ```bash
   curl -fsSL https://ollama.com/install.sh | sh
   ```

2. Pull a model:

   ```bash
   ollama pull qwen2.5:1.5b
   ```

   `qwen2.5:1.5b` is the model the install note suggests, because it is small enough for most machines. If your hardware can run a larger model, pull that instead.
3. With the Ollama daemon running, run `shmem install --provider ollama`. Plain `shmem install` also selects Ollama, but only when it finds no API key, Claude Code cloud setting, CLI sign-in, or hosted remote (item 5 in [How shmem chooses a provider](#how-shmem-chooses-a-provider)). Plain install then sets the reader model to `qwen2.5:1.5b` if it is pulled, otherwise to the first pulled model whose name does not contain `embed`.
4. If you pulled a model other than `qwen2.5:1.5b`, set `SHMEM_QA_MODEL` in `~/.shmem/.env` to its name. With `--provider ollama` and no `SHMEM_QA_MODEL`, shmem answers with `qwen2.5:1.5b`.
5. Optional: set `SHMEM_OLLAMA_URL` if the daemon is not at `http://localhost:11434`.

### Warning: embeddings use Go-native POTION unless Ollama embeddings are explicitly set

**Warning:** by default, even if Ollama is selected (`shmem install --provider ollama` or `SHMEM_QA_PROVIDER=ollama`), shmem uses the Go-native POTION embedder for embeddings, not Ollama. Ollama makes embeddings only if you set `SHMEM_EMBED_PROVIDER=ollama` and an Ollama `SHMEM_EMBED_MODEL`. Ollama writes the answers; POTION runs inside shmem and needs no setup (see [Embeddings use POTION by default](#embeddings-use-potion-by-default)). To embed with Ollama instead, see [Embed with Ollama](#embed-with-ollama).

### Embed with Ollama

To make embeddings with Ollama instead of POTION:

1. Pull an Ollama embedding model:

   ```bash
   ollama pull nomic-embed-text
   ```

2. Set `SHMEM_EMBED_PROVIDER=ollama`.
3. Set `SHMEM_EMBED_MODEL=nomic-embed-text` (or another Ollama embedding model).
4. Re-embed your existing facts (see [Re-embed your facts after changing the embedder](#re-embed-your-facts-after-changing-the-embedder)).

shmem reaches the daemon at `SHMEM_OLLAMA_URL` (default `http://localhost:11434`). Ollama has no POTION model. `SHMEM_EMBED_PROVIDER=ollama` with `SHMEM_EMBED_MODEL=potion-retrieval-32M` asks Ollama for a model it does not have, so semantic search stops and recall and `ask` use keyword search alone. As with OpenAI, set both variables: `SHMEM_EMBED_PROVIDER=ollama` with no model leaves embeddings off, and shmem warns. [When the embedder is misconfigured](#when-the-embedder-is-misconfigured) lists what you see in each case.

## Check and change the embedder

shmem chooses the embedder from two variables:

| You want | `SHMEM_EMBED_PROVIDER` | `SHMEM_EMBED_MODEL` |
|---|---|---|
| POTION (default) | unset | unset, or a POTION model such as `potion-retrieval-32M` |
| OpenAI or a compatible service | `openai` | an embedding model, e.g. `text-embedding-3-small` |
| Ollama | `ollama` | an embedding model, e.g. `nomic-embed-text` |
| No embeddings (keyword search only) | `off` | unset, or `off` (either `off` is enough) |

If `SHMEM_EMBED_MODEL` names a model that is not POTION and `SHMEM_EMBED_PROVIDER` is unset, shmem takes the embedding provider from `SHMEM_QA_PROVIDER`, then `SHMEM_LLM_PROVIDER`, then `ollama`; `shmem status` and `shmem install` say which one it took, and so does the warning when that provider fails. If the provider found this way has no embeddings API (for example `anthropic`), shmem makes no embedder, recall is keyword-only, and shmem warns. A name that starts with `potion-` but is not a POTION model, such as `potion-retrieval-64M`, is taken as a misspelling: embeddings stay off, with a warning. Set `SHMEM_EMBED_PROVIDER` whenever you leave POTION.

To check the embedder, run `shmem admin status` (or `shmem status -v`) and read its `Embeds:` line:

```
Embeds:  on (potion/potion-retrieval-32M, default) — 12/12 facts embedded
Embeds:  misconfigured — SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL; semantic search is off; recall is keyword-only
```

`shmem admin status` sends one test text to the embedder (a POTION model only once it is downloaded), so it catches a model that is missing or a server that does not answer. Plain `shmem status` has a short `Embeds:` line, marked `!` when a setting can't apply, and `shmem status --json` has an `embed_status` object (`level` `ok`, `note`, or `warn`).

If the line shows `broken`, `unavailable`, `misconfigured`, or `not verified`, see [When the embedder is misconfigured](#when-the-embedder-is-misconfigured) in the appendix for what each case means and how to fix it.

The embedding ranking is merged with the keyword ranking. POTION's ranking has weight 0.2 and the keyword ranking has 0.4. Ollama and OpenAI embedders have weight 0.4; this value is not tuned. `SHMEM_EMBED_WEIGHT` overrides the embedding ranking's weight.

An HTTP server (`shmem-mcp --transport streamable-http`) does not download the default POTION model on its own; it logs that recall is keyword-only. At startup it also checks the embedder and logs a `WARNING:` line when a setting can't apply or an Ollama or OpenAI embedder fails or does not answer. Run `shmem admin embed` with the same environment variables as the server, or set `SHMEM_EMBED_MODEL=potion-retrieval-32M` so the server downloads the model in the background on the first recall.

[Embedding index](../how-it-works/#embedding-index) explains how the embedding ranking fits into retrieval, and [Environment variables](../environment/) lists every embedding setting.

## Run without an LLM

**mock** uses no LLM at all. `recall_memory` and `shmem query` still work for keyword search. `shmem ask` fails with `Error: ask_memory requires an LLM that supports generation; configure SHMEM_QA_PROVIDER (e.g. anthropic) and ensure credentials are set`, and the `ask_memory` MCP tool returns the same text as an error. To use mock, set `SHMEM_QA_PROVIDER=mock` in `~/.shmem/.env`: `shmem install --provider mock` does not save it.

## Appendix

### When the embedder is misconfigured

A misconfigured embedder never makes capture, recall, or `ask` fail. In every case below, semantic search stops and recall uses keyword search alone. A server that accepts the connection but never replies also slows recall down (see the table). Facts embedded earlier do not help: shmem must also embed the question, and that fails too.

Every case except the last two is a setting you chose that can't apply, and shmem says so wherever you look:

- `shmem query` and `shmem ask` print a `shmem: warning [embedding]: …` line on stderr, once per command, with the fix. Their results are keyword results.
- `recall_memory` and `ask_memory` add a note to the first result of a local (stdio) MCP session, and again when a new outage starts after a recovery, for your agent to pass on.
- `get_stats` marks the `embedding=` entry of its `Indexes:` line `WARNING`, with the cause. A hosted server's signed-in callers see only that embeddings are unavailable on that server.
- `shmem status` shows `!` on its `Embeds:` line, and `shmem status --json` sets `embed_status.level` to `warn`.
- `shmem install` prints a `!` embeddings line under the answering model.
- The dashboard shows a banner.
- An HTTP server logs a `WARNING:` line at startup, and a `shmem: warning [embedding]: …` line when a call fails later, once at the start of each outage. Its callers' results carry no note: the embedder is the operator's to fix.

The table shows what each case prints. The `Embeds:` column is an excerpt of the line from `shmem admin status`, after `Embeds:  `; `…` marks text left out. The stderr column is what `shmem query` and `shmem ask` print. `SHMEM_QUIET=1` hides the stderr lines.

| Case | `Embeds:` line | `shmem query` / `shmem ask` stderr | Fix |
|---|---|---|---|
| The model is not on the server: an Ollama model not pulled, a POTION name sent to Ollama, a wrong OpenAI model name | `broken (ollama/<model>) — ollama embed status 404: …; semantic search is off; recall is keyword-only. Check that Ollama is running …` (OpenAI: `openai embed status 404`) | `shmem: warning [embedding]: the embedder failed: ollama embed status 404: …; semantic search is off; recall is keyword-only. Check that Ollama is running …` | `ollama pull <model>`, or correct `SHMEM_EMBED_MODEL` |
| The server does not answer: Ollama not running, a wrong `SHMEM_OLLAMA_URL` or `SHMEM_OPENAI_BASE_URL` | `broken (…) — ollama embed: Post "…/api/embed": … connection refused; semantic search is off; …` | the same `warning [embedding]` line, with the connection error | start Ollama, or correct the URL |
| The server accepts the connection but never replies | `not verified (…) — …; no answer within 6s. If it stays like this, each recall waits up to 2m0s per embedding call before falling back to keyword search` | the same `warning [embedding]` line, after a wait: each embedding call waits up to 2 minutes, and a recall makes two, so a recall can take about 4 minutes | start or restart the server, or correct the URL |
| OpenAI rejects the API key | `broken (openai/<model>) — openai embed status 401: …; semantic search is off; …` | the same `warning [embedding]` line, with the 401 | correct the key |
| `openai` with no API key | `broken (openai/<model>) — no API key for OpenAI embedder: …; semantic search is off; …` | `shmem: warning [embedding]: embeddings (openai/<model>): no API key for OpenAI embedder: …` | set `SHMEM_OPENAI_API_KEY` or `OPENAI_API_KEY` |
| `SHMEM_EMBED_PROVIDER=potion` with a name that is not a POTION model | `broken (potion/<name>) — unknown potion model "<name>" (try potion-retrieval-32M); …` | `shmem: warning [embedding]: embeddings (potion/<name>): unknown potion model "<name>" …` | use a POTION name, such as `potion-retrieval-32M` |
| A `potion-` name that is not a POTION model, with `SHMEM_EMBED_PROVIDER` unset | `misconfigured — SHMEM_EMBED_MODEL=potion-retrieval-64M is not a POTION model shmem knows (try potion-retrieval-32M); …` | `shmem: warning [embedding]: embeddings: SHMEM_EMBED_MODEL=potion-retrieval-64M is not a POTION model shmem knows …` | correct the name |
| A provider with no embeddings API: `SHMEM_EMBED_PROVIDER` set to `anthropic`, `gemini`, or an unknown name, or reached by the fallback above | `unavailable — provider "anthropic" has no embeddings API; set SHMEM_EMBED_PROVIDER=potion, ollama or openai; …` | `shmem: warning [embedding]: embeddings (anthropic/<model>): provider "anthropic" has no embeddings API …` | set `SHMEM_EMBED_PROVIDER` to `potion`, `ollama`, or `openai` |
| A provider other than `potion` with no `SHMEM_EMBED_MODEL` | `misconfigured — SHMEM_EMBED_PROVIDER=ollama has no default model; set SHMEM_EMBED_MODEL; …` | `shmem: warning [embedding]: embeddings: SHMEM_EMBED_PROVIDER=ollama has no default model …` | set `SHMEM_EMBED_MODEL` |
| A POTION model you set in `SHMEM_EMBED_MODEL` that can't arrive: `SHMEM_EMBED_DOWNLOAD` is off, the model cache is not writable, or its download started 5 minutes ago and has not finished (for example, offline) | `broken (potion/…) — model not downloaded yet (… from huggingface.co; …); recall is keyword-only until then`. The text in brackets says which | `shmem: warning [embedding]: embeddings (potion/…): the model is not downloaded …` | run `shmem admin embed` with network access to Hugging Face, set `GO_POTION_HOME` to a writable directory, or set `SHMEM_EMBED_MODEL=off` for keyword-only |
| The default POTION model is not downloaded: still downloading, or kept away by `SHMEM_EMBED_DOWNLOAD=off` or an unwritable cache | `on (potion/…, default) — model not downloaded yet (…); recall is keyword-only until then` | nothing | wait for the download, run `shmem admin embed`, or set `SHMEM_EMBED_MODEL=off` to run keyword-only on purpose |
| `SHMEM_EMBED_MODEL=off` or `SHMEM_EMBED_PROVIDER=off` | `off (SHMEM_EMBED_MODEL=off)` or `off (SHMEM_EMBED_PROVIDER=off)`, naming the variable you set | nothing | none: this turns embeddings off on purpose |

In the `broken`, `unavailable`, and `misconfigured` cases, `shmem admin embed` also exits with an error that names the cause. `shmem admin status --no-probe` sends no test text, so for an Ollama or OpenAI embedder it shows `configured (…) — …; not checked (--no-probe)`, which does not mean it works.
