### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts average 10,400 tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models — no other model is both cheaper *and* more accurate:

PLACEHOLDER_COST_FRONTIER

**The interesting result is how little the top of this chart now costs.** Claude Haiku 5.5 answers 95.0% of the benchmark at **$0.10 per million input tokens**: level with Claude Fable 5 and 3.4 points behind Claude Fable 5.2, the most accurate model in the study, at one eightieth of its price. Spending 80× more buys about three more correct answers per hundred questions. Between them on the frontier sit Claude Sonnet 5.5 (95.8%, $2.00) and Gemini 4 Neon (96.4%, $3.00). GPT-6 Luna, also at $0.10, reaches 93.8%.

That is a different shape again from the previous version of this page, where the best model under $1 was GLM-5.3 Flash at 94.4% for $0.15, and before that, when the cheap end topped out around 91-93%. The sub-$1 tier now reaches 95%, and the remaining premium buys the last three points. Claude Fable 5.2 is the first model in the study to clear 98%, and it costs less than Fable 5.1 ($8.00 against $10.00) while answering 1.6 points more.

Three caveats worth stating plainly, because they cut against the headline:

- **Gemini 3.8 Flash's $0.75 is promotional**, through the end of 2026. At its scheduled 2027 rate of $1.50 it moves off the value tier entirely at 92.0%.
- **Gemini 4 Carbon's $2.00 is introductory**, through 2026-11-30. At $4.00 from December it sits further below the frontier than it already does (95.6%, below Claude Sonnet 5.5 at the same $2.00).
- **Cheap and fast are not always the same axis.** Claude Haiku 5.5 happens to sit on both frontiers, at $0.10 and 2.4s, but GLM-5.3 Flash, the value leader before it, averages 7.8s per answer. If latency is the binding constraint rather than cost, read the latency chart, not this one.

### Latency frontier

Anthropic models ran through the Batch API for the main sweep, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

PLACEHOLDER_LATENCY_FRONTIER

GPT-5.6 Terra is the fastest model in the study, at 1.9s for 93.8%. From there the frontier is short: Claude Haiku 5.5 adds 1.2pp for half a second, and Claude Sonnet 5.5 another 0.8pp at 2.7s. The top of the frontier is no longer slow: Claude Fable 5.2 reaches 98.4% at 4.7s, faster than Claude Fable 5.1 (6.3s) and Claude Opus 5 (5.2s), both of which it outscores.

The tail matters more than the average for anything interactive. Qwen3.5 397B averages 70.7s per answer and its p90 is worse; Kimi K3 averages 18.4s. Gemini 4 Neon sits on the cost frontier at 96.4% but averages 19.5s, and Gemini 4 Carbon 14.6s. All are respectable on accuracy and hard to use behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (89.5% — evidence spread across several conversations) and **preference** (87.5% — inferring a preference never stated outright). The easiest are **single-session assistant** (98.8%) and **single-session user** (97.6%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest — from 77.4% to 97.7%. It is the category that most rewards a stronger model, and the one where retrieval and reasoning are hardest to separate: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot.
