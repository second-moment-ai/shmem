# Benchmarks

![LongMemEval efficient frontier: accuracy vs cost](../img/cost_frontier.png)

![LongMemEval efficient frontier: accuracy vs average latency](../img/efficient_frontier.png)

![LongMemEval efficient frontier: accuracy vs p90 latency](../img/efficient_frontier_p90.png)

## The task

[LongMemEval](https://arxiv.org/abs/2410.10813) is a benchmark for evaluating long-term memory in conversational AI. It tests whether a system can answer questions about past conversations spanning thousands of facts across multiple sessions.

The benchmark contains **500 questions** across six categories:

| Category | Count | Tests |
|----------|-------|-------|
| Temporal reasoning | 133 | "When did we last discuss caching?" — requires reasoning about dates and ordering |
| Multi-session | 133 | "What approaches have we tried for auth?" — spans multiple conversations |
| Knowledge update | 78 | "What's our current rate limit?" — most recent info should override earlier |
| Single-session (user) | 70 | "What did I say about the API design?" — retrieving specific user statements |
| Single-session (assistant) | 56 | "What code did you suggest for parsing?" — retrieving agent responses |
| Single-session (preference) | 30 | "What testing framework do I prefer?" — inferring preferences from patterns |

Each question has a ground-truth answer. shmem retrieves facts from the question's conversation history, a model answers from them, and an independent judge (Claude Sonnet 5) scores the answer.

## Setup

**Retrieval**: the same path `shmem ask` takes. Each question goes through shmem's QA pipeline, which fuses keyword, temporal and semantic ranks, then reranks, folds repeated facts together and pulls in facts linked to the ones it found, by session and by parent. The runs used v0.3.54, which also linked facts that share a rare identifier; v0.3.56 turned that link off by default, which leaves the share of gold evidence reaching the context unchanged on both LongMemEval-S and LoCoMo. The pipeline picks its own fact budget from the shape of the question, as it does in the product. The memory database is built once per question set using a mock LLM, so retrieval is identical for every model: what varies is only the model reading the retrieved context. Before this run, the harness called the store's recall directly with a fixed budget and skipped the pipeline's ranking stages, so earlier numbers on this page measured a path the product no longer takes (see [What changed](#what-changed-in-2026-12) below).

**QA model**: each model answers from the same retrieved facts, so within a corpus the comparison isolates reasoning over context. On the oracle corpus the pipeline sends every session the question comes with, about 22 facts and 27,000 characters (roughly 7,000 tokens) per question.

**Judge**: Claude Sonnet 5, with type-specific judging (preference questions accept superset answers; knowledge-update questions check for the most recent value). The judge grades the model's whole reply, with citation markers stripped. A shortcut that skips the judge applies only when the reply equals the ground truth exactly. On questions that offer a choice, the judge scores what the reply selects, not what it mentions.

**Token budget**: Anthropic models run with a 4,096-token output budget and every other model with 16,384. This matters more than it sounds. Models that reason before answering bill those reasoning tokens against the same budget as the answer, so too small a budget produces an empty answer rather than a wrong one, and an empty answer scores as wrong without ever looking like a failure. A handful of models still exhaust it; they are listed under [Known limitations](#known-limitations).

**Infrastructure**: Anthropic models through the Batch API, OpenAI models through OpenAI's API, Gemini models through the Gemini API, and every open-weight model through OpenRouter, one provider for that whole group, so a single rate card covers the cost axis.

## Results

500 questions per model, on both corpora, with the same code, corpus, settings and judge for every model. Sixteen models ran 2026-12-18. Claude Opus 5.6 and Claude Sonnet 5.6 ran 2026-12-21, the day they were released, on the same code, and replace Claude Opus 5 and Claude Sonnet 5.5. Nothing is carried over from runs before 2026-12-18.

### What changed in 2026-12

Earlier versions of this page were assembled from runs between 2026-09 and 2026-12, with models added as they were released. This version replaces all of them, for two reasons.

- **Scoring.** Since 2026-12-10 the judge grades the whole reply. Before then the harness first cut each reply down to a short answer with fixed rules, which could drop part of a correct answer, such as every bullet after the first or a qualifier on a later line. Models that answer at length lost the most to the old rule.
- **Retrieval.** The harness now retrieves through the QA pipeline, with its own budget, as described above. On the oracle corpus this barely changes what the model sees: the corpus holds only the evidence sessions, and both paths send nearly all of them. On the long haystack it changes a great deal (see [Long haystack](#long-haystack-longmemeval-s)).

Across the 15 models that were on the previous oracle leaderboard, accuracy rose by 1.3 points on average, 14 up and 1 down. The biggest gains went to open-weight models with long replies: Qwen3.8 Max +4.6, DeepSeek V4 Pro +3.2, Kimi K3 +2.8. Since the oracle context is the same as before, that gain is the scoring fix, plus run-to-run noise of about a point per model. Claude Haiku 5.5, re-run on the new code with the old direct retrieval as a control, scored 95.8% against 95.4% through the pipeline, a difference within noise.

Gemini Helium is new to the page, added the day it went GA. GPT-6.2 Astra and GPT-6.2 Sol, previously on the long-haystack table only, now appear on both, and six open-weight models join the long haystack for the first time. The previous page listed 34 models. This run covers the 18 that are each provider's current releases; superseded models (Claude Fable 5.1, GPT-6 Astra, GPT-5.6 Terra, Qwen3.5 397B, Gemini 3.8 Flash, Claude Haiku 4.5 and the rest) were not re-run and are no longer listed.
