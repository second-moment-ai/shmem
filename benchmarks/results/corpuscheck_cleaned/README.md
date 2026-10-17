# corpuscheck arms

Not product arms. These exist only to measure what the LongMemEval authors'
2025-09 cleaning is worth, on the 14 questions it touches.

    corpuscheck_cleaned{,_r2,_r3}   longmemeval_s_cleaned.json  (CURRENT upstream)
    corpuscheck_retired{,_r2,_r3}   longmemeval_s.json          (2024-10, RETIRED)

Three replicates each, per-type budgets, Opus 5 reader, Sonnet 5 judge.
Deterministic: 11/14 vs 8/14 in every replicate, the same three questions
flipping every time.

The directories were first committed as `_old` and `_upstream`, which read
exactly backwards — "upstream" was the retired corpus and "old" was the
current one. See ../PROVENANCE.md.
