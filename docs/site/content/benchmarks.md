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

**Retrieval**: the same path `shmem ask` takes. Each question goes through shmem's QA pipeline, which fuses keyword, temporal and semantic ranks, then reranks, folds repeated facts together and pulls in facts linked to the ones it found, by session, by parent and by shared identifiers. The pipeline picks its own fact budget from the shape of the question, as it does in the product. The memory database is built once per question set using a mock LLM, so retrieval is identical for every model: what varies is only the model reading the retrieved context. Before this run, the harness called the store's recall directly with a fixed budget and skipped the pipeline's ranking stages, so earlier numbers on this page measured a path the product no longer takes (see [What changed](#what-changed-in-2026-12) below).

**QA model**: each model answers from the same retrieved facts, so within a corpus the comparison isolates reasoning over context. On the oracle corpus the pipeline sends every session the question comes with, about 22 facts and 27,000 characters (roughly 7,000 tokens) per question.

**Judge**: Claude Sonnet 5, with type-specific judging (preference questions accept superset answers; knowledge-update questions check for the most recent value). The judge grades the model's whole reply, with citation markers stripped. A shortcut that skips the judge applies only when the reply equals the ground truth exactly. On questions that offer a choice, the judge scores what the reply selects, not what it mentions.

**Token budget**: Anthropic models run with a 4,096-token output budget and every other model with 16,384. This matters more than it sounds. Models that reason before answering bill those reasoning tokens against the same budget as the answer, so too small a budget produces an empty answer rather than a wrong one, and an empty answer scores as wrong without ever looking like a failure. A handful of models still exhaust it; they are listed under [Known limitations](#known-limitations).

**Infrastructure**: Anthropic models through the Batch API, OpenAI models through OpenAI's API, Gemini models through the Gemini API, and every open-weight model through OpenRouter, one provider for that whole group, so a single rate card covers the cost axis.

## Results

500 questions per model, all 18 models run 2026-12-18 on the same code, corpus, settings and judge, on both corpora. Every number on this page comes from that one run; nothing is carried over from earlier ones.

### What changed in 2026-12

Earlier versions of this page were assembled from runs between 2026-09 and 2026-12, with models added as they were released. This version replaces all of them, for two reasons.

- **Scoring.** Since 2026-12-10 the judge grades the whole reply. Before then the harness first cut each reply down to a short answer with fixed rules, which could drop part of a correct answer, such as every bullet after the first or a qualifier on a later line. Models that answer at length lost the most to the old rule.
- **Retrieval.** The harness now retrieves through the QA pipeline, with its own budget, as described above. On the oracle corpus this barely changes what the model sees: the corpus holds only the evidence sessions, and both paths send nearly all of them. On the long haystack it changes a great deal (see [Long haystack](#long-haystack-longmemeval-s)).

Across the 15 models that were on the previous oracle leaderboard, accuracy rose by 1.3 points on average, 14 up and 1 down. The biggest gains went to open-weight models with long replies: Qwen3.8 Max +4.6, DeepSeek V4 Pro +3.2, Kimi K3 +2.8. Since the oracle context is the same as before, that gain is the scoring fix, plus run-to-run noise of about a point per model. Claude Haiku 5.5, re-run on the new code with the old direct retrieval as a control, scored 95.8% against 95.4% through the pipeline, a difference within noise.

Gemini Helium is new to the page, added the day it went GA. GPT-6.2 Astra and GPT-6.2 Sol, previously on the long-haystack table only, now appear on both, and six open-weight models join the long haystack for the first time. The previous page listed 34 models. This run covers the 18 that are each provider's current releases; superseded models (Claude Fable 5.1, GPT-6 Astra, GPT-5.6 Terra, Qwen3.5 397B, Gemini 3.8 Flash, Claude Haiku 4.5 and the rest) were not re-run and are no longer listed.

| Model | Accuracy | Avg latency | Input $/Mt | Provider |
|-------|----------|-------------|------------|----------|
| Claude Fable 5.2 | **98.8%** | 2.9s\* | $8.00 | Anthropic |
| Claude Sonnet 5.5 | 97.2% | 2.3s\* | $2.00 | Anthropic |
| Gemini Helium | 96.8% | 4.1s | $1.50 | Google |
| Gemini 4 Neon | 96.6% | 8.8s | $3.00 | Google |
| Kimi K3 | 96.6% | 6.1s | $3.00 | Moonshot AI (OpenRouter) |
| Qwen3.8 Max | 96.6% | 24.1s | $2.00 | Alibaba (OpenRouter) |
| GLM-5.3 Flash | 96.0% | 3.4s | $0.15 | Z.ai (OpenRouter) |
| Amazon Ergo 1.0 | 96.0% | 5.3s | $1.00 | Amazon (OpenRouter) |
| GPT-6.2 Astra | 95.8% | 2.4s | $8.00 | OpenAI |
| Gemini 4 Carbon | 95.8% | 9.9s | $4.00 | Google |
| Claude Haiku 5.5 | 95.4% | 2.1s\* | $0.10 | Anthropic |
| Claude Opus 5 | 95.0% | 5.0s\* | $5.00 | Anthropic |
| GPT-6.2 Sol | 95.0% | 1.8s | $2.00 | OpenAI |
| Inkling Small | 94.8% | 5.8s | $0.45 | Thinking Machines (OpenRouter) |
| DeepSeek V4 Pro | 94.8% | 8.2s | $0.66 | DeepSeek (OpenRouter) |
| Gemma 4 31B | 94.2% | 1.5s | $0.10 | Google (OpenRouter) |
| GPT-6 Luna | 93.6% | 2.0s | $0.10 | OpenAI |
| GPT-6.1 Terra | 92.4% | 2.4s | $1.00 | OpenAI |

\* latency sampled over 101 questions; see below.

### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts run to thousands of tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models, where no other model is both cheaper *and* more accurate:

- **Claude Haiku 5.5** (95.4%, $0.10/Mt)
- **GLM-5.3 Flash** (96.0%, $0.15/Mt)
- **Gemini Helium** (96.8%, $1.50/Mt)
- **Claude Sonnet 5.5** (97.2%, $2.00/Mt)
- **Claude Fable 5.2** (98.8%, $8.00/Mt)

**The top of this chart still costs little.** Claude Haiku 5.5 answers 95.4% of the benchmark at **$0.10 per million input tokens**, and GLM-5.3 Flash 96.0% at $0.15. Claude Fable 5.2, the most accurate model in the study at 98.8%, costs 80 times as much as Haiku for about three more correct answers per hundred questions.

**Gemini Helium joins the frontier at $1.50**, scoring 96.8%: above every model that costs less, and 0.4 points behind Claude Sonnet 5.5 at $2.00. It is the cheapest model to clear 96.5%, and it displaces Amazon Ergo 1.0 ($1.00, 96.0%), which now ties GLM-5.3 Flash at nearly seven times the price.

The middle of the field is tight. Twelve of the 18 models score between 95.0% and 97.2%, a spread of eleven questions in 500, and run-to-run noise is about a point per model. Ranks inside that band are not stable; the frontier models are the ones to read.

One caveat cuts against the headline. **Cheap and fast are not always the same axis.** Claude Haiku 5.5 sits on both frontiers, at $0.10 and 2.1s, but GLM-5.3 Flash averages 3.4s and Gemini Helium 4.1s. If latency is the binding constraint, read the latency chart.

### Latency frontier

Anthropic models ran through the Batch API for the main run, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

- **Gemma 4 31B** (94.2%, 1.5s)
- **GPT-6.2 Sol** (95.0%, 1.8s)
- **Claude Haiku 5.5** (95.4%, 2.1s)
- **Claude Sonnet 5.5** (97.2%, 2.3s)
- **Claude Fable 5.2** (98.8%, 2.9s)

Gemma 4 31B is the fastest model in the study, at 1.5s for 94.2%. GPT-6.2 Sol adds 0.8 points at 1.8s, Claude Haiku 5.5 another 0.4 at 2.1s, and Claude Sonnet 5.5 reaches 97.2% at 2.3s. Claude Fable 5.2 tops the frontier at 98.8% in 2.9s, so the most accurate model is also among the quickest.

The tail matters more than the average for anything interactive. Qwen3.8 Max averages 24.1s per answer and scores 96.6%, level with Kimi K3 at 6.1s and Gemini 4 Neon at 8.8s. All three are respectable on accuracy, and Qwen is hard to use behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (91.8%, evidence spread across several conversations) and **preference** (93.3%, inferring a preference never stated outright). The easiest are **single-session assistant** (99.7%) and **single-session user** (98.8%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest, from 86.5% to 97.7%. It is the category that most rewards a stronger model: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot. Preference is the noisiest, with only 30 questions, so one answer moves a model by 3.3 points.

| Model | Temporal | Multi-session | Knowledge update | SS-User | SS-Asst | Preference |
|-------|------|------|------|------|------|------|
| Claude Fable 5.2 | 97.7% | 97.7% | 100.0% | 100.0% | 100.0% | 100.0% |
| Claude Sonnet 5.5 | 98.5% | 94.7% | 97.4% | 97.1% | 100.0% | 96.7% |
| Gemini Helium | 98.5% | 93.2% | 98.7% | 98.6% | 100.0% | 90.0% |
| Gemini 4 Neon | 97.7% | 94.0% | 98.7% | 95.7% | 100.0% | 93.3% |
| Kimi K3 | 97.0% | 92.5% | 96.2% | 100.0% | 100.0% | 100.0% |
| Qwen3.8 Max | 95.5% | 94.0% | 97.4% | 100.0% | 100.0% | 96.7% |
| GLM-5.3 Flash | 96.2% | 90.2% | 98.7% | 100.0% | 100.0% | 96.7% |
| Amazon Ergo 1.0 | 97.0% | 92.5% | 96.2% | 100.0% | 98.2% | 93.3% |
| GPT-6.2 Astra | 96.2% | 92.5% | 94.9% | 100.0% | 100.0% | 93.3% |
| Gemini 4 Carbon | 97.0% | 90.2% | 100.0% | 95.7% | 100.0% | 96.7% |
| Claude Haiku 5.5 | 94.0% | 91.0% | 100.0% | 98.6% | 98.2% | 96.7% |
| Claude Opus 5 | 94.0% | 93.2% | 97.4% | 97.1% | 100.0% | 86.7% |
| GPT-6.2 Sol | 93.2% | 92.5% | 97.4% | 97.1% | 100.0% | 93.3% |
| Inkling Small | 96.2% | 91.0% | 92.3% | 100.0% | 100.0% | 90.0% |
| DeepSeek V4 Pro | 95.5% | 91.0% | 96.2% | 100.0% | 100.0% | 83.3% |
| Gemma 4 31B | 94.7% | 87.2% | 96.2% | 100.0% | 98.2% | 96.7% |
| GPT-6 Luna | 93.2% | 88.7% | 97.4% | 98.6% | 100.0% | 83.3% |
| GPT-6.1 Terra | 89.5% | 86.5% | 94.9% | 100.0% | 100.0% | 93.3% |

### Known limitations

- **A few models still exhaust the output budget.** Reasoning models bill their thinking against the same budget as the answer, and a few run out before answering, mostly on multi-session questions. On the oracle corpus Gemini 4 Carbon returns an empty answer 5 times in 500, DeepSeek V4 Pro 3 times, and Gemini 4 Neon and GLM-5.3 Flash once each. On the long haystack, with eight times the context to reason over, Gemini 4 Neon does it 12 times, Gemini 4 Carbon 4, GLM-5.3 Flash 3, DeepSeek V4 Pro 2, and Claude Opus 5 and Qwen3.8 Max once each. Empty answers count as wrong, so those models are understated by roughly that much. The budget is held uniform across models rather than tuned per model, because a per-model budget would make the column mean different things in different rows.
- **Latency for Anthropic models is sampled**, not measured over the full 500 (see above).
- **One run per model.** Repeating a run with identical settings moves a model by about a point, so differences under two points between neighbours in the table are not meaningful on their own.
- **Benchmark labels set the answer prompt.** The question type that picks the answer prompt and the judge's rubric comes from the benchmark. In the product, shmem's question classifier assigns it, so these scores assume it assigns the type correctly.

## Long haystack (LongMemEval-S)

The leaderboard above uses the oracle corpus, which hands every model only the sessions that hold the answer, so it measures the reader alone. This section measures retrieval too. On `longmemeval_s_cleaned`, each question comes with about 48 sessions and 490 turns of history, and the evidence is buried among distractors. shmem has to find it before any model can read it.

![Long haystack: accuracy vs cost](../img/lme_s_cost_frontier.png)

![Long haystack: accuracy vs average latency](../img/lme_s_efficient_frontier.png)

500 questions per model, run 2026-12-18 alongside the oracle run, with the same retrieval path, answer prompt and judge. The pipeline sends about 219 facts per question, roughly 218,000 characters or 55,000 tokens, and the largest prompt is about 82,000 tokens, below every provider's long-context price tier. The question type is the benchmark's own label for each question and picks the answer prompt and the judge's rubric, as in the leaderboard above; the pipeline's budget comes from the question text, as in the product.

| Model | Accuracy | Avg latency | Input $/Mt |
|-------|----------|-------------|------------|
| Claude Fable 5.2 | **99.2%** | 4.0s\* | $8.00 |
| Claude Sonnet 5.5 | 97.0% | 3.6s\* | $2.00 |
| Kimi K3 | 95.2% | 10.2s | $3.00 |
| Gemini 4 Carbon | 95.0% | 12.9s | $4.00 |
| Gemini 4 Neon | 94.6% | 14.6s | $3.00 |
| Gemini Helium | 94.4% | 6.6s | $1.50 |
| Qwen3.8 Max | 94.4% | 39.3s | $2.00 |
| Claude Opus 5 | 94.0% | 7.4s\* | $5.00 |
| GPT-6.2 Astra | 93.8% | 3.1s | $8.00 |
| Amazon Ergo 1.0 | 93.6% | 7.5s | $1.00 |
| GLM-5.3 Flash | 93.0% | 6.4s | $0.15 |
| GPT-6.2 Sol | 93.0% | 2.0s | $2.00 |
| Claude Haiku 5.5 | 92.0% | 3.1s\* | $0.10 |
| DeepSeek V4 Pro | 92.0% | 13.1s | $0.66 |
| Inkling Small | 89.4% | 14.0s | $0.45 |
| GPT-6.1 Terra | 89.4% | 2.6s | $1.00 |
| GPT-6 Luna | 89.2% | 2.5s | $0.10 |
| Gemma 4 31B | 85.0% | 5.3s | $0.10 |

\* latency sampled over the same 101 questions as above, synchronously; the full runs went through the Batch API.

Cost frontier:

- **Claude Haiku 5.5** (92.0%, $0.10/Mt)
- **GLM-5.3 Flash** (93.0%, $0.15/Mt)
- **Amazon Ergo 1.0** (93.6%, $1.00/Mt)
- **Gemini Helium** (94.4%, $1.50/Mt)
- **Claude Sonnet 5.5** (97.0%, $2.00/Mt)
- **Claude Fable 5.2** (99.2%, $8.00/Mt)

Latency frontier:

- **GPT-6.2 Sol** (93.0%, 2.0s)
- **GPT-6.2 Astra** (93.8%, 3.1s)
- **Claude Sonnet 5.5** (97.0%, 3.6s)
- **Claude Fable 5.2** (99.2%, 4.0s)

**Claude Fable 5.2 leads at 99.2%**, as high as on the oracle corpus, in 4.0s. Claude Sonnet 5.5 follows at 97.0%, and then a pack of six models between 94.0% and 95.2%, led by Kimi K3 and Gemini 4 Carbon.

**Retrieval now finds nearly all the evidence.** Measured without any model, 99.6% of the benchmark's gold evidence turns reach the context through the pipeline, against 96.9% through the direct recall the harness used before. The pipeline gets there by sending more: about 2.4 times the context of the old fixed budgets. That raises input cost per question by the same factor. At $0.10 per million tokens, Claude Haiku 5.5 costs about half a cent per question; Claude Fable 5.2 about 44 cents.

**What is left is the reader.** With the evidence in context, the gap between the oracle and long-haystack scores is the cost of reading through 200-odd facts with distractors among them. The strongest models barely pay it: Claude Fable 5.2 and Claude Sonnet 5.5 score within half a point of their oracle numbers. The cheaper ones pay the most. Claude Haiku 5.5 drops from 95.4% to 92.0%, GPT-6 Luna from 93.6% to 89.2%, Inkling Small from 94.8% to 89.4%, and Gemma 4 31B from 94.2% to 85.0%. If your memory store is large, read this table rather than the one above.

**Against the previous long-haystack run**, which used direct recall with per-type budgets, the eleven models in both runs rose by 0.7 points on average, 8 up, 2 down and 1 flat. The gains concentrate at the top: Claude Fable 5.2 +1.8 and Claude Sonnet 5.5 +2.2, both significant on a paired test of the same questions. Claude Haiku 5.5 run both ways on the new code isolates the retrieval change: 90.0% through direct recall, 92.0% through the pipeline.

On cost, Claude Sonnet 5.5 is the step worth noticing: 2.6 points over Gemini Helium for a third more per token.

---

## LoCoMo

[LoCoMo](https://arxiv.org/abs/2402.11753) is a second benchmark for conversational memory, with 1,540 questions across 10 multi-session conversations (5,882 facts total). It tests four categories: open-domain, temporal, single-hop, and multi-hop retrieval.

LoCoMo is a harder retrieval challenge than LongMemEval's oracle corpus because evidence is scattered across sessions and often uses different vocabulary than the question. At 50 retrieved facts, keyword search misses critical evidence — 93% of evidence turns share no keywords with the question. Sending all facts (400–700 per conversation) bypasses this retrieval bottleneck.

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
