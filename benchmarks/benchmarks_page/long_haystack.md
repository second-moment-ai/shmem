## Long haystack (LongMemEval-S)

The leaderboard above uses the oracle corpus, which hands every model only the sessions that hold the answer, so it measures the reader alone. This section measures retrieval too. On `longmemeval_s_cleaned`, each question comes with about 48 sessions and 490 turns of history, and the evidence is buried among distractors. shmem has to find it before any model can read it.

![Long haystack: accuracy vs cost](../img/lme_s_cost_frontier.png)

![Long haystack: accuracy vs average latency](../img/lme_s_efficient_frontier.png)

500 questions per model, run alongside the oracle run (2026-12-18, and 2026-12-21 for Claude Opus 5.6 and Claude Sonnet 5.6), with the same retrieval path, answer prompt and judge. The pipeline sends about 219 facts per question, roughly 218,000 characters or 55,000 tokens, and the largest prompt is about 82,000 tokens, below every provider's long-context price tier. The question type is the benchmark's own label for each question and picks the answer prompt and the judge's rubric, as in the leaderboard above; the pipeline's budget comes from the question text, as in the product.

PLACEHOLDER_S_LEADERBOARD

\* latency sampled over the same 101 questions as above, synchronously; the full runs went through the Batch API.

PLACEHOLDER_S_FRONTIERS

**Claude Fable 5.2 leads at 99.2%**, as high as on the oracle corpus, in 4.0s. Claude Opus 5.6 follows at 98.4% and Claude Sonnet 5.6 at 96.4%, and then a pack of five models between 94.4% and 95.2%, led by Kimi K3 and Gemini 4 Carbon.

**Retrieval now finds nearly all the evidence.** Measured without any model, 99.6% of the benchmark's gold evidence turns reach the context through the pipeline, against 96.9% through the direct recall the harness used before. The pipeline gets there by sending more: about 2.4 times the context of the old fixed budgets. That raises input cost per question by the same factor. At $0.10 per million tokens, Claude Haiku 5.5 costs about half a cent per question; Claude Fable 5.2 about 44 cents.

**What is left is the reader.** With the evidence in context, the gap between the oracle and long-haystack scores is the cost of reading through 200-odd facts with distractors among them. The strongest models barely pay it: Claude Fable 5.2 scores slightly higher here than on the oracle corpus, and Claude Opus 5.6 0.6 points lower. Claude Sonnet 5.6 drops 2.0 points, and the cheaper models pay the most. Claude Haiku 5.5 drops from 95.4% to 92.0%, GPT-6 Luna from 93.6% to 89.2%, Inkling Small from 94.8% to 89.4%, and Gemma 4 31B from 94.2% to 85.0%. If your memory store is large, read this table rather than the one above.

**Against the previous long-haystack run**, which used direct recall with per-type budgets, the eleven models in both runs rose by 0.7 points on average, 8 up, 2 down and 1 flat. The gains concentrate at the top: Claude Fable 5.2 +1.8 and Claude Sonnet 5.5 +2.2, both significant on a paired test of the same questions. (Claude Sonnet 5.5 and Claude Opus 5 ran both ways and count in this comparison; the leaderboard now lists their 5.6 successors, which have no earlier run.) Claude Haiku 5.5 run both ways on the new code isolates the retrieval change: 90.0% through direct recall, 92.0% through the pipeline.

On cost, two steps are worth noticing. Claude Sonnet 5.6 scores 2.0 points over Gemini Helium for a third more per token, and Claude Opus 5.6 comes within 0.8 points of Claude Fable 5.2 at half the price.
