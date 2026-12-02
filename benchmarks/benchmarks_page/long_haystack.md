## Long haystack (LongMemEval-S)

The leaderboard above uses the oracle corpus, which hands every model only the sessions that hold the answer, so it measures the reader alone. This section measures retrieval too. On `longmemeval_s_cleaned`, each question comes with about 48 sessions and 490 turns of history, and the evidence is buried among distractors. shmem has to find it before any model can read it.

![Long haystack: accuracy vs cost](../img/lme_s_cost_frontier.png)

![Long haystack: accuracy vs average latency](../img/lme_s_efficient_frontier.png)

500 questions per model, run 2026-11-19; Amazon Ergo 1.0 was added 2026-12-01 under the same settings. Retrieval sends a budget of facts per question type, from 15 for single-session-user questions to 110 for multi-session ones, ranked by fusing keyword and POTION embedding ranks. The answer prompt and the Claude Sonnet 5 judge are the same as above. The question type is the benchmark's own label for each question: it picks the budget and, as in the leaderboard above, the answer prompt and the judge's rubric. In the product shmem's question classifier assigns the type, with a coarser default budget table (25 facts for knowledge-update, 85 for temporal, 120 otherwise), so these scores assume the type is known. Claude Opus 5 was re-run as a control against the previous best on this corpus, a 2026-10 run under an earlier prompt and retrieval setup: it scored 94.8% against 94.2% then, a difference within noise.

PLACEHOLDER_S_LEADERBOARD

\* latency sampled over the same 101 questions as above, synchronously; the full runs went through the Batch API.

PLACEHOLDER_S_FRONTIERS

**Claude Fable 5.2 leads at 97.4%**, ahead of Gemini 4 Neon (94.6%) by a margin that holds up on a paired test of the same questions, and it answers in 3.2s. Claude Sonnet 5.5, Claude Opus 5 and Gemini 4 Neon form a second tier within a few questions of each other, but Neon takes 14 seconds per answer.

**The cheaper models lose the most when the haystack is real.** Claude Haiku 5.5 drops from 95.0% on the oracle corpus to 91.6% here, GPT-6 Luna from 93.8% to 89.6%, and GPT-6.1 Terra from 91.8% to 88.8%. Claude Sonnet 5.5 and Claude Fable 5.2 each lose about a point. With fifty to a hundred retrieved facts and distractors among them, the reader has to do more of the work, and the stronger models do it better. If your memory store is large, read this table rather than the one above.

Amazon Ergo 1.0 also loses about a point, from 94.4% to 93.4%, and at $1.00 it joins the cost frontier between Claude Haiku 5.5 and Claude Sonnet 5.5.

A few answers came back empty and count as wrong: 3 for Claude Fable 5.2, 3 for Gemini 4 Neon, 4 for Gemini 4 Carbon and 1 for Amazon Ergo 1.0.
