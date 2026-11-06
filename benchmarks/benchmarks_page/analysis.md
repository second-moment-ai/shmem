### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts average 10,400 tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models — no other model is both cheaper *and* more accurate:

PLACEHOLDER_COST_FRONTIER

**The interesting result is how flat the top of this chart has become.** GLM-5.3 Flash answers 94.4% of the benchmark at **$0.15 per million input tokens**. That is within half a point of Claude Opus 5 and 2.4 points of Claude Fable 5.1, the most accurate model in the study, at one sixty-seventh of Fable's price. Spending 67× more buys about two more correct answers per hundred questions.

That is a different shape from the last time we ran this. Then, the cheap end of the frontier topped out around 91-93% and the top of the leaderboard was held by models costing $3-10/Mt; the gap was worth paying for if accuracy mattered. Now the sub-$1 tier reaches 94%, and the remaining premium buys the last two or three points rather than the last five.

Two caveats worth stating plainly, because they cut against the headline:

- **Gemini 3.8 Flash's $0.75 is promotional**, through the end of 2026. At its scheduled 2027 rate of $1.50 it moves off the value tier entirely at 92.0%.
- **Cheap and fast are not the same axis.** GLM-5.3 Flash averages 7.8s per answer against Claude Haiku 4.5's 2.6s. If latency is the binding constraint rather than cost, this chart is the wrong one to read.

### Latency frontier

Anthropic models ran through the Batch API for the main sweep, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

PLACEHOLDER_LATENCY_FRONTIER

Claude Haiku 4.5 is the fastest model in the study and the cheapest way to stay above 90%. From there the frontier is unusually tight: GPT-6 Astra adds 3.8pp for 0.7s, and Claude Opus 5 reaches 94.8% at 5.2s — faster than eleven models that score below it.

The tail matters more than the average for anything interactive. Qwen3.5 397B averages 70.7s per answer and its p90 is worse; Kimi K3 averages 18.4s. Both are respectable on accuracy and unusable behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (88.8% — evidence spread across several conversations) and **preference** (87.9% — inferring a preference never stated outright). The easiest are **single-session assistant** (98.8%) and **single-session user** (97.3%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest — from 77.4% to 94.0%. It is the category that most rewards a stronger model, and the one where retrieval and reasoning are hardest to separate: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot.
