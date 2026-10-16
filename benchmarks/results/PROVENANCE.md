# Corpus provenance for the 2026-10 arms

The result files in `e2e500_*`, `abst_v1` and `budget_v1` predate the corpus
digest that runs now record automatically, so their provenance is written down
here instead.

## What they were measured against

    corpus   longmemeval_s, locally modified
    sha256   d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442
    bytes    277383467
    source   a local file dating from 2026-02, derived from upstream by a step
             that was not kept

Upstream `longmemeval_s` is
`08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894`
(278025796 bytes), unchanged since 2024-10-13.

## How the two differ

Diffed field by field:

- Same 500 question ids, same `answer_session_ids`, same question-type counts.
- Every surviving session byte-identical, in the original order.
- **623 empty (zero-turn) sessions dropped.** Inert: `buildDBForItem` inserts
  one fact per turn, so a zero-turn session contributes nothing either way.
- **15 non-empty 12-turn distractor sessions removed from 14 questions.** Not
  duplicates, not evidence, no shared date or content pattern, no explanation.

The 14 affected questions are `0862e8bf`, `118b2229`, `2ebe6c90`, `370a8ff4`,
`4f54b7c9`, `5025383b`, `60472f9c`, `6d550036`, `a2f3aa27`, `ad7109d1`,
`gpt4_7abb270c`, `gpt4_d12ceb0e`, `gpt4_d31cdae3`, `gpt4_d6585ce8`.

## What that is worth: 0.6 points

Retrieval was run over both corpora for those 14 questions at a budget of 50.
The retrieved fact sets differ — 24 to 48 of 50 facts shared, since the extra
distractors compete for budget — but **gold-evidence recall is identical on
all 14**, including the one question that scores 0.75 under both. Every answer
session retrieved from one corpus is retrieved from the other.

That is not sufficient, and assuming it was would have been wrong. Identical
evidence does not imply an identical answer, because the reader also sees the
distractors that came with it. Running the 14 end to end, per-type budgets,
Opus 5 reader, Sonnet 5 judge, three replicates each:

    locally modified corpus   11/14   (78.6%, all three replicates)
    upstream corpus            8/14   (57.1%, all three replicates)

Every question is stable across replicates within an arm, and the same three
questions flip between arms every time: `4f54b7c9` (multi-session),
`ad7109d1` (single-session-user), `gpt4_d6585ce8` (temporal-reasoning). All
three have gold recall 1.00 under BOTH corpora — the reader had the evidence
and missed anyway, because the surrounding distractors changed.

The pipeline is therefore deterministic here, and the other 486 questions have
byte-identical inputs, so the correction substitutes directly:

    per-type budgets, modified corpus   471/500   94.2%
    per-type budgets, upstream corpus   468/500   93.6%

**Treat 93.6% as the per-type number.** The other arms in this directory are
subject to the same correction of up to three questions and have not been
re-measured; their relative ordering is unaffected, since the 14 questions are
common to every arm.
