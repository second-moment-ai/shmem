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

**Judge**: Claude Sonnet 5, with type-specific judging (preference questions accept superset answers; knowledge-update questions check for the most recent value). Anthropic models are judged via the Batch API; other providers run synchronously.

**Token budget**: every non-Anthropic model runs with a 16,384-token output budget. This matters more than it sounds. Models that reason before answering bill those reasoning tokens against the same budget as the answer, so too small a budget produces an empty answer rather than a wrong one — and an empty answer scores as wrong without ever looking like a failure. A handful of models still exhaust it (noted below).

**Infrastructure**: Anthropic and OpenAI models via their own APIs, Gemini via the Gemini API, and every open-weight model via OpenRouter — one provider for that whole group, so a single rate card covers the cost axis.

## Results

500 questions per model, 50 max facts, Claude Sonnet 5 judge, run 2026-09-14.

| Model | Accuracy | Avg latency | Input $/Mt | Provider |
|-------|----------|-------------|------------|----------|
| Claude Fable 5.1 | **96.2%** | 6.3s\* | $10.00 | Anthropic |
| Claude Fable 5 | 95.8% | 6.8s\* | $10.00 | Anthropic |
| Claude Opus 5 | 95.6% | 5.2s\* | $5.00 | Anthropic |
| GLM-5.3 Flash | 95.2% | 7.8s | $0.15 | Z.ai (OpenRouter) |
| Inkling Small | 94.2% | 4.8s | $0.45 | Thinking Machines (OpenRouter) |
| Claude Opus 4.8 | 94.0% | 3.3s\* | $5.00 | Anthropic |
| GPT-6 Astra | 94.0% | 3.3s | $10.00 | OpenAI |
| Kimi K3 | 94.0% | 18.4s | $2.65 | Moonshot AI (OpenRouter) |
| Claude Sonnet 4.6 | 93.8% | 4.8s\* | $3.00 | Anthropic |
| GLM-5.2 | 93.8% | 9.1s | $0.68 | Z.ai (OpenRouter) |
| Claude Opus 4.5 | 93.6% | 4.5s\* | $5.00 | Anthropic |
| Claude Sonnet 5 | 93.6% | 3.5s\* | $2.00 | Anthropic |
| GLM-5.3 | 93.6% | 6.9s | $1.40 | Z.ai (OpenRouter) |
| DeepSeek V4.1 Flash | 93.2% | 14.6s | $0.15 | DeepSeek (OpenRouter) |
| Qwen3.5 397B | 93.2% | 70.7s | $0.55 | Alibaba (OpenRouter) |
| DeepSeek V4 Pro | 93.0% | 15.2s | $0.66 | DeepSeek (OpenRouter) |
| GPT-5.6 Sol | 92.6% | 3.9s | $4.00 | OpenAI |
| Inkling | 92.6% | 9.4s | $1.00 | Thinking Machines (OpenRouter) |
| Gemini 3.8 Flash | 92.4% | 3.8s | $0.75 | Google |
| Gemma 4 31B | 92.4% | 5.1s | $0.09 | Google (OpenRouter) |
| Qwen3.8 Max | 92.2% | 33.7s | $2.00 | Alibaba (OpenRouter) |
| Claude Haiku 4.5 | 91.4% | 2.6s\* | $1.00 | Anthropic |
| Gemini 3.1 Pro | 90.8% | 9.8s | $2.00 | Google |
| Gemma 4 26B A4B | 89.0% | 7.0s | $0.09 | Google (OpenRouter) |

\* latency sampled over 101 questions; see below.

### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts average 10,400 tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models — no other model is both cheaper *and* more accurate:

- **Gemma 4 31B** (92.4%, $0.09/Mt)
- **GLM-5.3 Flash** (95.2%, $0.15/Mt)
- **Claude Opus 5** (95.6%, $5.00/Mt)
- **Claude Fable 5.1** (96.2%, $10.00/Mt)

**The interesting result is how flat the top of this chart has become.** GLM-5.3 Flash answers 95.2% of the benchmark at **$0.15 per million input tokens** — within 1 percentage point of the most accurate model in the study, at one sixty-seventh of its price. Spending 67× more buys one additional correct answer per hundred questions.

That is a different shape from the last time we ran this. Then, the cheap end of the frontier topped out around 91-93% and the top of the leaderboard was held by models costing $3-10/Mt; the gap was worth paying for if accuracy mattered. Now the sub-$1 tier reaches 95%, and the remaining premium buys the last percentage point rather than the last five.

Two caveats worth stating plainly, because they cut against the headline:

- **Gemini 3.8 Flash's $0.75 is promotional**, through the end of 2026. At its scheduled 2027 rate of $1.50 it moves off the value tier entirely at 92.4%.
- **Cheap and fast are not the same axis.** GLM-5.3 Flash averages 7.8s per answer against Claude Haiku 4.5's 2.6s. If latency is the binding constraint rather than cost, this chart is the wrong one to read.

### Latency frontier

Anthropic models ran through the Batch API for the main sweep, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

- **Claude Haiku 4.5** (91.4%, 2.6s)
- **GPT-6 Astra** (94.0%, 3.3s)
- **Inkling Small** (94.2%, 4.8s)
- **Claude Opus 5** (95.6%, 5.2s)
- **Claude Fable 5.1** (96.2%, 6.3s)

Claude Haiku 4.5 is the fastest model in the study and the cheapest way to stay above 91%. From there the frontier is unusually tight: GPT-6 Astra adds 2.6pp for 0.7s, and Claude Opus 5 reaches 95.6% at 5.2s — faster than eleven models that score below it.

The tail matters more than the average for anything interactive. Qwen3.5 397B averages 70.7s per answer and its p90 is worse; Kimi K3 averages 18.4s. Both are respectable on accuracy and unusable behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (89.2% — evidence spread across several conversations) and **preference** (87.8% — inferring a preference never stated outright). The easiest are **single-session assistant** (98.9%) and **single-session user** (97.4%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest — from 78.9% to 94.0%. It is the category that most rewards a stronger model, and the one where retrieval and reasoning are hardest to separate: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot.

| Model | Temporal | Multi-session | Knowledge update | SS-User | SS-Asst | Preference |
|-------|------|------|------|------|------|------|
| Claude Fable 5.1 | 96.2% | 94.0% | 97.4% | 100.0% | 100.0% | 86.7% |
| Claude Fable 5 | 95.5% | 93.2% | 97.4% | 98.6% | 100.0% | 90.0% |
| Claude Opus 5 | 94.7% | 93.2% | 97.4% | 98.6% | 98.2% | 93.3% |
| GLM-5.3 Flash | 95.5% | 91.7% | 97.4% | 98.6% | 98.2% | 90.0% |
| Inkling Small | 97.0% | 90.2% | 92.3% | 100.0% | 100.0% | 80.0% |
| Claude Opus 4.8 | 97.0% | 88.0% | 92.3% | 98.6% | 100.0% | 90.0% |
| GPT-6 Astra | 94.7% | 91.7% | 91.0% | 98.6% | 98.2% | 90.0% |
| Kimi K3 | 94.7% | 89.5% | 93.6% | 100.0% | 100.0% | 86.7% |
| Claude Sonnet 4.6 | 97.0% | 89.5% | 91.0% | 95.7% | 100.0% | 90.0% |
| GLM-5.2 | 94.0% | 89.5% | 93.6% | 97.1% | 98.2% | 96.7% |
| Claude Opus 4.5 | 95.5% | 87.2% | 93.6% | 100.0% | 98.2% | 90.0% |
| Claude Sonnet 5 | 96.2% | 90.2% | 91.0% | 95.7% | 98.2% | 90.0% |
| GLM-5.3 | 94.0% | 90.2% | 92.3% | 95.7% | 100.0% | 93.3% |
| DeepSeek V4.1 Flash | 94.7% | 89.5% | 89.7% | 97.1% | 100.0% | 90.0% |
| Qwen3.5 397B | 93.2% | 91.0% | 93.6% | 94.3% | 98.2% | 90.0% |
| DeepSeek V4 Pro | 92.5% | 88.7% | 91.0% | 98.6% | 100.0% | 93.3% |
| GPT-5.6 Sol | 94.7% | 91.0% | 91.0% | 92.9% | 96.4% | 86.7% |
| Inkling | 94.7% | 88.7% | 88.5% | 97.1% | 100.0% | 86.7% |
| Gemini 3.8 Flash | 96.2% | 88.0% | 89.7% | 97.1% | 98.2% | 80.0% |
| Gemma 4 31B | 94.0% | 86.5% | 93.6% | 98.6% | 98.2% | 83.3% |
| Qwen3.8 Max | 91.7% | 87.2% | 91.0% | 95.7% | 100.0% | 96.7% |
| Claude Haiku 4.5 | 92.5% | 88.0% | 89.7% | 98.6% | 96.4% | 80.0% |
| Gemini 3.1 Pro | 95.5% | 85.7% | 91.0% | 92.9% | 98.2% | 73.3% |
| Gemma 4 26B A4B | 94.7% | 78.9% | 85.9% | 97.1% | 98.2% | 80.0% |

### Known limitations

- **A few models still exhaust the output budget.** At 16,384 tokens, Qwen3.5 397B returns an empty answer on 1.4% of questions (7 of 500) and DeepSeek V4.1 Flash on 1.0% (5 of 500), after 30-240 seconds of reasoning. GLM-5.3 and DeepSeek V4 Pro do it once or twice each. Those count as wrong, so those models are understated by roughly that much, and the budget is held uniform across models rather than tuned per model, because a per-model budget would make the column mean different things in different rows.
- **Latency for Anthropic models is sampled**, not measured over the full 500 (see above).
- **One benchmark, one retrieval configuration.** LongMemEval at 50 facts measures reading comprehension over retrieved context. It does not measure retrieval on a corpus where the right facts are hard to find — see LoCoMo below, where they are.

---

## LoCoMo

[LoCoMo](https://arxiv.org/abs/2402.11753) is a second benchmark for conversational memory, with 1,540 questions across 10 multi-session conversations (5,882 facts total). It tests four categories: open-domain, temporal, single-hop, and multi-hop retrieval.

LoCoMo is a harder retrieval challenge than LongMemEval because evidence is scattered across sessions and often uses different vocabulary than the question. At 50 retrieved facts, keyword search misses critical evidence — 93% of evidence turns share no keywords with the question. Sending all facts (400–700 per conversation) bypasses this retrieval bottleneck.

**These LoCoMo numbers are from an earlier run and were not re-measured for this refresh** — they are reported here for the retrieval finding, not for model comparison.

### Results

| Config | Overall | open_domain | temporal | single_hop | multi_hop |
|--------|---------|-------------|----------|------------|-----------|
| shmem + Opus (all facts) | **84.1%** | 90.2% | 87.2% | 71.6% | 56.2% |
| shmem + Sonnet (all facts) | 79.8% | 87.7% | 79.5% | 69.4% | 44.9% |
| shmem + Opus (50 facts) | 71.8% | 80.0% | 78.5% | 47.2% | 50.0% |
| shmem + Sonnet (50 facts) | 68.3% | 76.2% | 74.8% | 45.0% | 45.8% |
| Letta | 74.0% | — | — | — | — |
| Mem0 | 68.5% | — | — | — | — |
| Zep | 63.8% | — | — | — | — |

With all facts, shmem beats Letta by 10pp (84.1% vs 74.0%) and Mem0 by 16pp. The biggest gain is single_hop (+24pp), where the retrieval fix surfaces evidence that keyword search missed.

### Key findings

- **Date context matters**: Using conversation-era dates instead of today's date improved temporal accuracy by 9pp
- **Retrieval is the bottleneck**: 98% of LoCoMo's "single_hop" questions require evidence from 2+ sessions, and keyword IDF can't find evidence that uses different vocabulary than the question
- **All-facts mode works for small conversations**: For conversations under 1,000 facts (~25K tokens), sending everything outperforms selective retrieval
- **Multi-hop remains hardest**: Even with all facts and Opus, multi-hop is 56.2% — these require cross-topic reasoning that's genuinely difficult
