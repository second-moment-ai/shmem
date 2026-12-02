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

Each question has a ground-truth answer. The system retrieves up to 50 facts, then a QA model generates an answer from them. An independent judge (Claude Sonnet 5) scores correctness.

## Setup

**Retrieval**: shmem's multi-index retrieval (keyword + temporal + semantic) with `max_facts=50`. The memory database is built once per question set using a mock LLM, so retrieval is identical for every model — what varies is only the model reading the retrieved context.

**QA model**: each model answers from the same retrieved facts, so the comparison isolates reasoning over context rather than retrieval quality. Prompts average **10,400 input tokens**; answers are short, typically under 300 characters.

**Judge**: Claude Sonnet 5, with type-specific judging (preference questions accept superset answers; knowledge-update questions check for the most recent value). A shortcut that skips the judge now applies only when the answer equals the ground truth exactly. It used to apply whenever the ground truth appeared anywhere in the answer, which credited an answer for naming the right option while choosing the wrong one. On questions that offer a choice, the judge scores what the answer selects, not what it mentions.

**Token budget**: every non-Anthropic model runs with a 16,384-token output budget. This matters more than it sounds. Models that reason before answering bill those reasoning tokens against the same budget as the answer, so too small a budget produces an empty answer rather than a wrong one — and an empty answer scores as wrong without ever looking like a failure. A handful of models still exhaust it (noted below).

**Infrastructure**: Anthropic and OpenAI models via their own APIs, Gemini via the Gemini API, and every open-weight model via OpenRouter — one provider for that whole group, so a single rate card covers the cost axis.

## Results

500 questions per model, 50 max facts, Claude Sonnet 5 judge. Answers generated 2026-09-14; every answer re-scored with the current judge 2026-10-26. The re-score moved each model by at most 1.4 points, and two re-scores of the same answers disagreed on 1 question in 500.

Six models were added 2026-11-09 and 10 with the same corpus, settings and judge: Claude Sonnet 5.5, Claude Haiku 5.5, GPT-6.1 Terra, GPT-5.6 Terra, GPT-6 Luna and GPT-5.6 Luna. The OpenAI models ran synchronously over all 500 questions, one model at a time at concurrency 6, as in the main run. Claude Sonnet 5.5 and Haiku 5.5 ran through the Batch API, with latency from the same 101-question sample as the other Anthropic models. Claude Haiku 4.5, re-run alongside them as a control, scored the same 90.2% it did in October.

Three more were added 2026-11-18, again with the same corpus, settings and judge: Claude Fable 5.2, Gemini 4 Neon and Gemini 4 Carbon. The two Gemini models ran synchronously over all 500 questions at concurrency 8, side by side. Their first pass used an 8,192-token output budget by mistake; the 11 questions that came back empty were asked again at 16,384, which leaves every other answer as it would have been, since the budget only changes answers that reach it. Claude Fable 5.2 ran through the Batch API, with latency from the 101-question sample.

Amazon Ergo 1.0 was added 2026-12-01, again with the same corpus, settings and judge. It ran through OpenRouter, synchronously over all 500 questions at concurrency 6, alongside its long-haystack run on the same machine.
