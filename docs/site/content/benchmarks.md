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

| Model | Accuracy | Avg latency | Input $/Mt | Provider |
|-------|----------|-------------|------------|----------|
| Claude Opus 5.6 | **99.0%** | — | $4.00 | Anthropic |
| Claude Fable 5.2 | 98.8% | 2.9s\* | $8.00 | Anthropic |
| Claude Sonnet 5.6 | 98.4% | — | $2.00 | Anthropic |
| Gemini Helium | 96.8% | 4.1s | $1.50 | Google |
| Gemini 4 Neon | 96.6% | 8.8s | $3.00 | Google |
| Kimi K3 | 96.6% | 6.1s | $3.00 | Moonshot AI (OpenRouter) |
| Qwen3.8 Max | 96.6% | 24.1s | $2.00 | Alibaba (OpenRouter) |
| GLM-5.3 Flash | 96.0% | 3.4s | $0.15 | Z.ai (OpenRouter) |
| Amazon Ergo 1.0 | 96.0% | 5.3s | $1.00 | Amazon (OpenRouter) |
| GPT-6.2 Astra | 95.8% | 2.4s | $8.00 | OpenAI |
| Gemini 4 Carbon | 95.8% | 9.9s | $4.00 | Google |
| Claude Haiku 5.5 | 95.4% | 2.1s\* | $0.10 | Anthropic |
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
- **Claude Sonnet 5.6** (98.4%, $2.00/Mt)
- **Claude Opus 5.6** (99.0%, $4.00/Mt)

**The top of this chart still costs little.** Claude Haiku 5.5 answers 95.4% of the benchmark at **$0.10 per million input tokens**, and GLM-5.3 Flash 96.0% at $0.15. Claude Opus 5.6, the top scorer at 99.0%, costs 40 times as much as Haiku for between three and four more correct answers per hundred questions. It ties Claude Fable 5.2 (98.8%, one question apart, well within run-to-run noise) at half the price, which is enough to take Fable off this frontier; on the long haystack below, Fable still leads.

**Gemini Helium joins the frontier at $1.50**, scoring 96.8%: above every model that costs less, and 1.6 points behind Claude Sonnet 5.6 at $2.00. It is the cheapest model to clear 96.5%, and it displaces Amazon Ergo 1.0 ($1.00, 96.0%), which now ties GLM-5.3 Flash at nearly seven times the price.

The middle of the field is tight. Ten of the 18 models score between 95.0% and 96.8%, a spread of nine questions in 500, and run-to-run noise is about a point per model. Ranks inside that band are not stable; the frontier models are the ones to read.

One caveat cuts against the headline. **Cheap and fast are not always the same axis.** Claude Haiku 5.5 sits on both frontiers, at $0.10 and 2.1s, but GLM-5.3 Flash averages 3.4s and Gemini Helium 4.1s. If latency is the binding constraint, read the latency chart.

### Latency frontier

Anthropic models ran through the Batch API for the main run, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

- **Gemma 4 31B** (94.2%, 1.5s)
- **GPT-6.2 Sol** (95.0%, 1.8s)
- **Claude Haiku 5.5** (95.4%, 2.1s)
- **GPT-6.2 Astra** (95.8%, 2.4s)
- **Claude Fable 5.2** (98.8%, 2.9s)

Gemma 4 31B is the fastest model in the study, at 1.5s for 94.2%. GPT-6.2 Sol adds 0.8 points at 1.8s, Claude Haiku 5.5 another 0.4 at 2.1s, and GPT-6.2 Astra reaches 95.8% at 2.4s. Claude Fable 5.2 tops the frontier at 98.8% in 2.9s.

Claude Opus 5.6 and Claude Sonnet 5.6 have no latency sample yet, so they are left off the latency charts and show a dash in the table.

The tail matters more than the average for anything interactive. Qwen3.8 Max averages 24.1s per answer and scores 96.6%, level with Kimi K3 at 6.1s and Gemini 4 Neon at 8.8s. All three are respectable on accuracy, and Qwen is hard to use behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (91.8%, evidence spread across several conversations) and **preference** (93.3%, inferring a preference never stated outright). The easiest are **single-session assistant** (99.7%) and **single-session user** (98.8%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest, from 86.5% to 97.7%. It is the category that most rewards a stronger model: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot. Preference is the noisiest, with only 30 questions, so one answer moves a model by 3.3 points.

| Model | Temporal | Multi-session | Knowledge update | SS-User | SS-Asst | Preference |
|-------|------|------|------|------|------|------|
| Claude Opus 5.6 | 98.5% | 97.7% | 100.0% | 100.0% | 100.0% | 100.0% |
| Claude Fable 5.2 | 97.7% | 97.7% | 100.0% | 100.0% | 100.0% | 100.0% |
| Claude Sonnet 5.6 | 97.7% | 97.0% | 100.0% | 100.0% | 98.2% | 100.0% |
| Gemini Helium | 98.5% | 93.2% | 98.7% | 98.6% | 100.0% | 90.0% |
| Gemini 4 Neon | 97.7% | 94.0% | 98.7% | 95.7% | 100.0% | 93.3% |
| Kimi K3 | 97.0% | 92.5% | 96.2% | 100.0% | 100.0% | 100.0% |
| Qwen3.8 Max | 95.5% | 94.0% | 97.4% | 100.0% | 100.0% | 96.7% |
| GLM-5.3 Flash | 96.2% | 90.2% | 98.7% | 100.0% | 100.0% | 96.7% |
| Amazon Ergo 1.0 | 97.0% | 92.5% | 96.2% | 100.0% | 98.2% | 93.3% |
| GPT-6.2 Astra | 96.2% | 92.5% | 94.9% | 100.0% | 100.0% | 93.3% |
| Gemini 4 Carbon | 97.0% | 90.2% | 100.0% | 95.7% | 100.0% | 96.7% |
| Claude Haiku 5.5 | 94.0% | 91.0% | 100.0% | 98.6% | 98.2% | 96.7% |
| GPT-6.2 Sol | 93.2% | 92.5% | 97.4% | 97.1% | 100.0% | 93.3% |
| Inkling Small | 96.2% | 91.0% | 92.3% | 100.0% | 100.0% | 90.0% |
| DeepSeek V4 Pro | 95.5% | 91.0% | 96.2% | 100.0% | 100.0% | 83.3% |
| Gemma 4 31B | 94.7% | 87.2% | 96.2% | 100.0% | 98.2% | 96.7% |
| GPT-6 Luna | 93.2% | 88.7% | 97.4% | 98.6% | 100.0% | 83.3% |
| GPT-6.1 Terra | 89.5% | 86.5% | 94.9% | 100.0% | 100.0% | 93.3% |

### Known limitations

- **A few models still exhaust the output budget.** Reasoning models bill their thinking against the same budget as the answer, and a few run out before answering, mostly on multi-session questions. On the oracle corpus Gemini 4 Carbon returns an empty answer 5 times in 500, DeepSeek V4 Pro 3 times, and Gemini 4 Neon and GLM-5.3 Flash once each. On the long haystack, with eight times the context to reason over, Gemini 4 Neon does it 12 times, Gemini 4 Carbon 4, GLM-5.3 Flash 3, DeepSeek V4 Pro 2, and Qwen3.8 Max once. Claude Opus 5.6 returns an empty answer once on each corpus and Claude Sonnet 5.6 twice on the long haystack, all on temporal questions; the Batch API results do not record why. Empty answers count as wrong, so those models are understated by roughly that much. The budget is held uniform across models rather than tuned per model, because a per-model budget would make the column mean different things in different rows.
- **Latency for Anthropic models is sampled**, not measured over the full 500 (see above).
- **One run per model.** Repeating a run with identical settings moves a model by about a point, so differences under two points between neighbours in the table are not meaningful on their own.
- **Benchmark labels set the answer prompt.** The question type that picks the answer prompt and the judge's rubric comes from the benchmark. In the product, shmem's question classifier assigns it, so these scores assume it assigns the type correctly.

## Long haystack (LongMemEval-S)

The leaderboard above uses the oracle corpus, which hands every model only the sessions that hold the answer, so it measures the reader alone. This section measures retrieval too. On `longmemeval_s_cleaned`, each question comes with about 48 sessions and 490 turns of history, and the evidence is buried among distractors. shmem has to find it before any model can read it.

![Long haystack: accuracy vs cost](../img/lme_s_cost_frontier.png)

![Long haystack: accuracy vs average latency](../img/lme_s_efficient_frontier.png)

500 questions per model, run alongside the oracle run (2026-12-18, and 2026-12-21 for Claude Opus 5.6 and Claude Sonnet 5.6), with the same retrieval path, answer prompt and judge. The pipeline sends about 219 facts per question, roughly 218,000 characters or 55,000 tokens, and the largest prompt is about 82,000 tokens, below every provider's long-context price tier. The question type is the benchmark's own label for each question and picks the answer prompt and the judge's rubric, as in the leaderboard above; the pipeline's budget comes from the question text, as in the product.

| Model | Accuracy | Avg latency | Input $/Mt |
|-------|----------|-------------|------------|
| Claude Fable 5.2 | **99.2%** | 4.0s\* | $8.00 |
| Claude Opus 5.6 | 98.4% | — | $4.00 |
| Claude Sonnet 5.6 | 96.4% | — | $2.00 |
| Kimi K3 | 95.2% | 10.2s | $3.00 |
| Gemini 4 Carbon | 95.0% | 12.9s | $4.00 |
| Gemini 4 Neon | 94.6% | 14.6s | $3.00 |
| Gemini Helium | 94.4% | 6.6s | $1.50 |
| Qwen3.8 Max | 94.4% | 39.3s | $2.00 |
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
- **Claude Sonnet 5.6** (96.4%, $2.00/Mt)
- **Claude Opus 5.6** (98.4%, $4.00/Mt)
- **Claude Fable 5.2** (99.2%, $8.00/Mt)

Latency frontier:

- **GPT-6.2 Sol** (93.0%, 2.0s)
- **GPT-6.2 Astra** (93.8%, 3.1s)
- **Claude Fable 5.2** (99.2%, 4.0s)

**Claude Fable 5.2 leads at 99.2%**, as high as on the oracle corpus, in 4.0s. Claude Opus 5.6 follows at 98.4% and Claude Sonnet 5.6 at 96.4%, and then a pack of five models between 94.4% and 95.2%, led by Kimi K3 and Gemini 4 Carbon.

**Retrieval now finds nearly all the evidence.** Measured without any model, 99.6% of the benchmark's gold evidence turns reach the context through the pipeline, against 96.9% through the direct recall the harness used before. The pipeline gets there by sending more: about 2.4 times the context of the old fixed budgets. That raises input cost per question by the same factor. At $0.10 per million tokens, Claude Haiku 5.5 costs about half a cent per question; Claude Fable 5.2 about 44 cents.

**What is left is the reader.** With the evidence in context, the gap between the oracle and long-haystack scores is the cost of reading through 200-odd facts with distractors among them. The strongest models barely pay it: Claude Fable 5.2 scores slightly higher here than on the oracle corpus, and Claude Opus 5.6 0.6 points lower. Claude Sonnet 5.6 drops 2.0 points, and the cheaper models pay the most. Claude Haiku 5.5 drops from 95.4% to 92.0%, GPT-6 Luna from 93.6% to 89.2%, Inkling Small from 94.8% to 89.4%, and Gemma 4 31B from 94.2% to 85.0%. If your memory store is large, read this table rather than the one above.

**Against the previous long-haystack run**, which used direct recall with per-type budgets, the eleven models in both runs rose by 0.7 points on average, 8 up, 2 down and 1 flat. The gains concentrate at the top: Claude Fable 5.2 +1.8 and Claude Sonnet 5.5 +2.2, both significant on a paired test of the same questions. (Claude Sonnet 5.5 and Claude Opus 5 ran both ways and count in this comparison; the leaderboard now lists their 5.6 successors, which have no earlier run.) Claude Haiku 5.5 run both ways on the new code isolates the retrieval change: 90.0% through direct recall, 92.0% through the pipeline.

On cost, two steps are worth noticing. Claude Sonnet 5.6 scores 2.0 points over Gemini Helium for a third more per token, and Claude Opus 5.6 comes within 0.8 points of Claude Fable 5.2 at half the price.

---

## LoCoMo

[LoCoMo](https://arxiv.org/abs/2402.11753) is a second benchmark for conversational memory: 10 long conversations between two people, 5,882 turns in all, and 1,540 questions about them once the adversarial category (questions with no answer in the conversation) is left out. It has four categories: single-hop (841 questions), temporal (321), multi-hop (282) and open-domain (96). Its evidence is scattered across sessions and often worded differently from the question, which makes it a harder retrieval test than LongMemEval's oracle corpus.

Run 2026-12-18 (Claude Opus 5.6 and Claude Sonnet 5.6 on 2026-12-21) with the same setup as LongMemEval: retrieval through shmem's QA pipeline at its own budget, the model's whole reply graded by Claude Sonnet 5. The pipeline sends about 220 facts per question, roughly 42,000 characters. Claude Haiku 5.5 was also run on the old path, which sends every fact of the conversation (369 to 689, roughly 123,000 characters), as a control.

| Model | Overall | Single-hop | Temporal | Multi-hop | Open-domain |
|-------|---------|------------|----------|-----------|-------------|
| Claude Fable 5.2 | **89.5%** | 91.4% | 92.5% | 79.4% | 92.7% |
| Claude Opus 5.6 | 89.1% | 92.3% | 90.3% | 77.3% | 91.7% |
| Claude Sonnet 5.6 | 86.6% | 91.1% | 87.5% | 72.3% | 85.4% |
| GLM-5.3 Flash | 83.3% | 90.1% | 84.4% | 67.7% | 65.6% |
| Amazon Ergo 1.0 | 83.2% | 89.9% | 86.0% | 67.0% | 63.5% |
| Gemini Helium | 83.0% | 88.9% | 83.5% | 70.6% | 65.6% |
| Claude Haiku 5.5 | 81.4% | 87.8% | 83.2% | 67.0% | 62.5% |
| *Claude Haiku 5.5, every fact* | *87.1%* | *91.6%* | *88.8%* | *78.7%* | *67.7%* |

### Findings

- **Claude Fable 5.2 reaches 89.5%**, the best LoCoMo score shmem has recorded, with Claude Opus 5.6 close behind at 89.1%. The previous best, 84.1%, came from an older Opus model sending every fact.
- **On conversations this small, sending everything still wins.** Claude Haiku 5.5 scores 87.1% with every fact and 81.4% through the pipeline. On a paired test of the same questions, every-fact answers are right on 126 questions the pipeline gets wrong, against 38 the other way. Multi-hop questions lose the most (11.7 points). A whole LoCoMo conversation fits easily in the answer model's context, but the pipeline caps its budget by the shape of the question, so it never sends a small store whole.
- **Retrieval finds more of the evidence than before.** Measured without a model, the share of LoCoMo's annotated evidence that reaches the context rose from 87.80% to 91.54% between v0.3.53 and this run, with no change in how many facts are sent.
- **Multi-hop remains the hardest category**, from 67.0% to 79.4%: these questions join facts from different sessions that share little vocabulary.

Scores published for other memory systems use different answer models, judges and judge prompts, and judge prompts alone can move a LoCoMo score by several points, so we do not set them beside these.
