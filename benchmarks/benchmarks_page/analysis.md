### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts average 10,400 tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models — no other model is both cheaper *and* more accurate:

PLACEHOLDER_COST_FRONTIER

**The interesting result is how little the top of this chart now costs.** Claude Haiku 5.5 answers 95.0% of the benchmark at **$0.10 per million input tokens**: level with Claude Fable 5 and 1.8 points behind Claude Fable 5.1, the most accurate model in the study, at one hundredth of Fable's price. Spending 100× more buys about two more correct answers per hundred questions. Among models at $5/Mt or less, only Claude Sonnet 5.5 (95.8%, $2.00) scores higher. GPT-6 Luna, also at $0.10, reaches 94.0%.

That is a different shape again from the previous version of this page, where the best model under $1 was GLM-5.3 Flash at 94.4% for $0.15, and before that, when the cheap end topped out around 91-93%. The sub-$1 tier now reaches 95%, and the remaining premium buys the last one or two points.

Two caveats worth stating plainly, because they cut against the headline:

- **Gemini 3.8 Flash's $0.75 is promotional**, through the end of 2026. At its scheduled 2027 rate of $1.50 it moves off the value tier entirely at 92.0%.
- **Cheap and fast are not the same axis, and the newest models have no published latency yet.** Claude Haiku 5.5, Claude Sonnet 5.5 and the four GPT-5.6/GPT-6 Terra and Luna models were run for accuracy only, so they appear on the cost chart and in the tables but not on the latency charts. If latency is the binding constraint rather than cost, read the latency frontier below, which covers only measured models.

### Latency frontier

Anthropic models ran through the Batch API for the main sweep, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

PLACEHOLDER_LATENCY_FRONTIER

Claude Haiku 4.5 is the fastest model in the study and the cheapest way to stay above 90%. From there the frontier is unusually tight: GPT-6 Astra adds 3.8pp for 0.7s, and Claude Opus 5 reaches 94.8% at 5.2s — faster than eleven models that score below it.

The tail matters more than the average for anything interactive. Qwen3.5 397B averages 70.7s per answer and its p90 is worse; Kimi K3 averages 18.4s. Both are respectable on accuracy and unusable behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (88.9% — evidence spread across several conversations) and **preference** (87.6% — inferring a preference never stated outright). The easiest are **single-session assistant** (98.9%) and **single-session user** (97.5%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest — from 77.4% to 95.5%. It is the category that most rewards a stronger model, and the one where retrieval and reasoning are hardest to separate: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot.
