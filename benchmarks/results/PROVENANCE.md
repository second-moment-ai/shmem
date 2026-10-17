# Corpus provenance for the 2026-10 arms

The result files in `e2e500_*`, `abst_v1` and `budget_v1` predate the corpus
digest that runs now record automatically, so their provenance is written down
here instead.

## What they were measured against

    corpus   longmemeval_s_cleaned.json
    sha256   d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442
    bytes    277383467
    source   https://huggingface.co/datasets/xiaowu0162/longmemeval-cleaned

**This is the LongMemEval authors' current release, downloaded unmodified.**
The local copy is byte-identical to what they publish. Their README has
pointed at this release since 2025-09:

> **[2025/09]** We have further cleaned up the history sessions to prevent
> interference on answer correctness.

## A correction, since the wrong version was briefly recorded here

An earlier revision of this file described the corpus as "locally modified"
with "no record of how it was produced", and reported a correction of
94.2% → 93.6%. **Both were wrong, and the correction is withdrawn.**

What happened: the file was diffed against `xiaowu0162/longmemeval`, the
authors' **2024-10** release, and the differences were read as local damage.
They are the authors' own cleaning. The 2024 repo is superseded; the file we
have is current.

Against that retired corpus, `_s_cleaned` differs by:

- **623 empty (zero-turn) sessions.** Inert either way — `buildDBForItem`
  inserts one fact per turn, so a zero-turn session contributes nothing.
- **15 non-empty distractor sessions across 14 questions**, removed by the
  authors for interfering with answer correctness.

Measured end to end on those 14 questions, per-type budgets, Opus 5 reader,
Sonnet 5 judge, three replicates each, deterministic every time:

    longmemeval_s_cleaned (current)   11/14   78.6%
    longmemeval_s         (retired)    8/14   57.1%

The retired corpus scores **worse**, which is the direction the authors'
change predicts: they removed distractors that were interfering with
correctness. The same three questions flip every replicate — `4f54b7c9`,
`ad7109d1`, `gpt4_d6585ce8` — each with gold-evidence recall 1.00 under both,
so the reader had the evidence and was pushed off it by the interfering
distractors.

## What these arms are worth

**94.2% for per-type budgets stands.** It was measured against the current
upstream corpus, and it is reproducible by anyone who runs
`scripts/fetch-datasets.sh`, which now fetches that corpus and verifies its
digest. The same holds for the other arms in this directory.
