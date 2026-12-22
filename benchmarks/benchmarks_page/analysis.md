### Cost frontier

Input-token pricing, verified against each provider's own rate card on the day of the run. Input dominates: prompts run to thousands of tokens against answers of a few hundred, so ranking by input price ranks by what a run actually costs.

The Pareto-optimal models, where no other model is both cheaper *and* more accurate:

PLACEHOLDER_COST_FRONTIER

**The top of this chart still costs little.** Claude Haiku 5.5 answers 95.4% of the benchmark at **$0.10 per million input tokens**, and GLM-5.3 Flash 96.0% at $0.15. Claude Opus 5.6, the top scorer at 99.0%, costs 40 times as much as Haiku for between three and four more correct answers per hundred questions. It ties Claude Fable 5.2 (98.8%, one question apart, well within run-to-run noise) at half the price, which is enough to take Fable off this frontier; on the long haystack below, Fable still leads.

**Gemini Helium joins the frontier at $1.50**, scoring 96.8%: above every model that costs less, and 1.6 points behind Claude Sonnet 5.6 at $2.00. It is the cheapest model to clear 96.5%, and it displaces Amazon Ergo 1.0 ($1.00, 96.0%), which now ties GLM-5.3 Flash at nearly seven times the price.

The middle of the field is tight. Ten of the 18 models score between 95.0% and 96.8%, a spread of nine questions in 500, and run-to-run noise is about a point per model. Ranks inside that band are not stable; the frontier models are the ones to read.

One caveat cuts against the headline. **Cheap and fast are not always the same axis.** Claude Haiku 5.5 sits on both frontiers, at $0.10 and 2.1s, but GLM-5.3 Flash averages 3.4s and Gemini Helium 4.1s. If latency is the binding constraint, read the latency chart.

### Latency frontier

Anthropic models ran through the Batch API for the main run, which records no per-call timing. Their latency comes from a synchronous re-run over a 101-question stratified sample, at the same concurrency as every other model, and is marked with an asterisk in the table. Accuracy is always the full 500-question number.

PLACEHOLDER_LATENCY_FRONTIER

Gemma 4 31B is the fastest model in the study, at 1.5s for 94.2%. GPT-6.2 Sol adds 0.8 points at 1.8s, Claude Haiku 5.5 another 0.4 at 2.1s, and GPT-6.2 Astra reaches 95.8% at 2.4s. Claude Fable 5.2 tops the frontier at 98.8% in 2.9s.

Claude Opus 5.6 and Claude Sonnet 5.6 have no latency sample yet, so they are left off the latency charts and show a dash in the table.

The tail matters more than the average for anything interactive. Qwen3.8 Max averages 24.1s per answer and scores 96.6%, level with Kimi K3 at 6.1s and Gemini 4 Neon at 8.8s. All three are respectable on accuracy, and Qwen is hard to use behind a prompt someone is waiting on.

### By question type

Averaged across all models, the hardest categories are **multi-session** (91.8%, evidence spread across several conversations) and **preference** (93.3%, inferring a preference never stated outright). The easiest are **single-session assistant** (99.7%) and **single-session user** (98.8%): finding one statement in one conversation is close to solved.

Multi-session is where the spread between models is widest, from 86.5% to 97.7%. It is the category that most rewards a stronger model: the facts that answer the question rarely share vocabulary with each other, so the model has to do the joining that keyword search cannot. Preference is the noisiest, with only 30 questions, so one answer moves a model by 3.3 points.
