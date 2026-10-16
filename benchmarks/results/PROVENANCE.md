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

## What that is worth

Retrieval was run over both corpora for those 14 questions at a budget of 50.
The retrieved fact sets differ — 24 to 48 of 50 facts shared, since the extra
distractors compete for budget — but **gold-evidence recall is identical on
all 14**, including the one question that scores 0.75 under both. Every answer
session retrieved from one corpus is retrieved from the other.

So the evidence reaching the reader did not change, on 14 of 500 questions,
with the rest of the corpus identical. The arms below are read as measured.
Anything published from them should name the corpus, and anything new should
be run against upstream bytes, which is now the default.
