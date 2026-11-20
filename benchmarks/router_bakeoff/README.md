# Router bake-off

Can a small static embedding route `shmem ask` questions? This measures
classification only: no reader model and no retrieval.

## Measures

- **A. Agreement with the regex types.** On every distinct LongMemEval,
  LoCoMo and BEAM question, how often the six-way embedding router
  (`qa.embedRouter`, POTION nearest exemplar) gives the same type as today's
  regexes (`qa.DefaultRouter`), overall, per regex type and per benchmark.
  The router "as built" is run through the production Go code; a numpy
  replica of it is checked against that output question by question and
  then used for an exploratory sweep of its threshold and margin. The sweep
  is tuned on the questions it is scored on, so no swept setting is a
  result.
- **B. Template routing on real asks.** A private hand-labelled set of real
  questions, with an exemplar pool and a held-out test split. Arms are fit on
  the exemplar pool only; every threshold and hyperparameter is chosen by
  cross-validation inside the pool (leave-one-out for the nearest-exemplar
  and k-nearest arms, 5-fold grouped by identical text for the others),
  fixed, and the test split is scored once. Its numbers are not published
  here.
- **C. Out-of-domain check.** The arms fixed in B, scored on the 600
  relabelled benchmark questions in `../router_labels` (guideline v1). Those
  labels are one labeller's reading and unreviewed.

B and C embed the masked question (entities replaced by placeholders) and,
separately, the raw question, because production would have to mask
automatically. For C the masked benchmark text is a rule-based draft.

## Arms (B and C), all multi-label over the eight templates

1. Baselines: predict nothing; predict the most common templates of the pool
   (how many, chosen by cross-validation); map the regex type to a template
   (knowledge-update to `status-latest`, temporal to `recent-activity`).
2. Nearest exemplar: a template's score is the highest cosine similarity to a
   pool question carrying it; accept above a per-template threshold.
3. k-nearest vote, k = 5 and 10: the share of the k nearest pool questions
   carrying the template; per-template threshold.
4. Per-template centroid: cosine to the mean of the pool questions carrying
   the template minus cosine to the mean of those that do not; threshold.
5. Per-template logistic regression on the embeddings (balanced class
   weights; C and per-template threshold by cross-validation).

Metrics: per-template precision, recall and F1 with 95% bootstrap intervals
(resampling questions, 2,000 draws); micro and macro F1; exact-set match;
false-match rate (share of predicted templates that are wrong); abstain rate
(share given no template) against the true none rate; the paired bootstrap
difference in micro F1 against the most-common baseline. Intervals that
overlap mean the arms are not ranked.

Models: `potion-base-32m` (production's router model) and `potion-base-8m`,
the two POTION models in the local cache. No other model of that size was
available without a download.

## Running

```bash
# 1. question text and labels, outside the repo
python3 bench_questions.py --data "$SHMEM_DATA_DIR" --out "$WORK/bench_all.jsonl" \
    [--masked "$WORK/bench_masked.jsonl"]
# 2. embeddings and regex types from the production Go code
for m in potion-base-32m potion-base-8m; do
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m \
      -exemplars internal/qa/embed_exemplars.go -out "$WORK/vec_$m-exemplars.jsonl"
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m \
      -in "$WORK/bench_all.jsonl" -fields question,masked -regex-field question \
      -out "$WORK/vec_$m-bench.jsonl"
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m \
      -in "$WORK/real_asks.jsonl" -fields question,masked -regex-field question \
      -out "$WORK/vec_$m-real.jsonl"
done
# 3. the bake-off (numpy, scikit-learn)
python3 bakeoff.py --work "$WORK" --dataset "$DATASET_RELEASE_DIR" --out "$WORK/results"
```

`bakeoff.py` also needs `$WORK/asbuilt_bench.jsonl`: the production router's
decision for each benchmark question (`{id, type}`), written by calling
`routerClassifier.classify` from a throwaway test in `internal/qa`. The
replica check in Measure A compares against it. Set `GO_POTION_HOME` to the
go-potion cache.

## Results: Measure A (benchmark questions)

n = 4,273 distinct questions (LongMemEval 500, LoCoMo 1,974, BEAM 1,799).
The numpy replica at the production setting (threshold 0.35, margin 0.08)
matches the Go router on all 4,273.

| arm | overall | recall aggregative | recall temporal | recall preference | recall knowledge-update | kept at default | default moved off | non-default to a wrong non-default | LongMemEval | LoCoMo | BEAM |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| always default (baseline) | 67.9% (2902) | 0.0% | 0.0% | 0.0% | 0.0% | 100.0% | 0.0% | 0.0% | 47.2% | 72.9% | 68.1% |
| embedRouter as built (potion-base-32m, 0.35/0.08) | 61.7% (2638) | 19.6% (90/460) | 17.7% (106/599) | 33.8% (89/263) | 14.3% (7/49) | 80.8% | 19.2% (556/2902) | 7.4% (101/1371) | 48.0% | 65.9% | 61.0% |
| replica, potion-base-8m, 0.35/0.08 | 60.9% (2603) | 18.5% | 18.9% | 29.3% | 14.3% | 80.0% | 20.0% | 8.2% | 49.2% | 64.4% | 60.3% |
| sweep best, 0.6/0.0 (tuned on these questions) | 68.1% (2909) | 2.4% | 1.3% | 4.2% | 8.2% | 99.1% | 0.9% | 0.8% | 48.0% | 73.3% | 67.9% |

The router as built agrees with the regexes on 61.7% of questions, below
the 67.9% a router that always says default would get, because it moves 19%
of regex-default questions to another type while recovering under a third
of each non-default type. The best swept setting reaches 68.1% only by
abstaining on nearly everything: no threshold and margin in the sweep both
keeps defaults and recovers the regex types. Sweep, overall agreement
(potion-base-32m):

| threshold \ margin | 0.0 | 0.02 | 0.05 | 0.08 | 0.12 | 0.16 | 0.2 | 0.3 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| 0.0 | 27.8 | 41.7 | 53.9 | 60.4 | 64.8 | 66.4 | 67.5 | 67.9 |
| 0.3 | 38.9 | 46.7 | 54.9 | 60.5 | 64.8 | 66.4 | 67.5 | 67.9 |
| 0.35 | 49.6 | 53.5 | 58.0 | 61.7 | 65.1 | 66.4 | 67.5 | 67.9 |
| 0.4 | 57.8 | 59.1 | 61.6 | 63.6 | 65.5 | 66.6 | 67.5 | 67.9 |
| 0.5 | 66.8 | 67.0 | 67.1 | 67.3 | 67.3 | 67.4 | 67.8 | 67.9 |
| 0.6 | 68.1 | 68.1 | 68.1 | 68.1 | 68.1 | 68.0 | 67.9 | 67.9 |

## Results: Measure C (600 relabelled benchmark questions)

Labels unreviewed, one labeller; 546 of the 600 carry `by-person`, so micro
F1 here is mostly `by-person`. Micro F1 [95% bootstrap interval], n = 600:

| arm | 32m masked | 32m raw | 8m masked | 8m raw |
|---|---|---|---|---|
| none | 0.00 | 0.00 | 0.00 | 0.00 |
| most common | 0.07 [0.06, 0.08] | 0.07 [0.06, 0.08] | 0.07 [0.06, 0.08] | 0.07 [0.06, 0.09] |
| regex map | 0.09 [0.06, 0.11] | 0.09 [0.06, 0.11] | 0.09 [0.06, 0.11] | 0.09 [0.06, 0.11] |
| nearest exemplar | 0.09 [0.07, 0.11] | 0.02 [0.01, 0.04] | 0.07 [0.05, 0.09] | 0.03 [0.02, 0.05] |
| kNN vote k=5 | 0.49 [0.47, 0.51] | 0.20 [0.18, 0.22] | 0.53 [0.51, 0.55] | 0.24 [0.21, 0.26] |
| kNN vote k=10 | 0.52 [0.50, 0.53] | 0.28 [0.25, 0.30] | 0.55 [0.53, 0.57] | 0.43 [0.40, 0.46] |
| centroid | 0.48 [0.46, 0.50] | 0.37 [0.34, 0.39] | 0.45 [0.44, 0.47] | 0.43 [0.41, 0.46] |
| logistic regression | 0.59 [0.56, 0.61] | 0.47 [0.43, 0.50] | 0.46 [0.43, 0.48] | 0.39 [0.36, 0.41] |

Per-template F1, potion-base-32m, masked text (positives in brackets):

| arm | recent-activity (64) | keyword-lookup (26) | prior-decision (22) | procedure (30) | locate (1) | status-latest (94) | by-person (546) | exact-identifier (2) |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| regex map | 0.06 | 0.00 | 0.00 | 0.00 | 0.00 | 0.53 | 0.00 | 0.00 |
| kNN vote k=10 | 0.19 | 0.10 | 0.08 | 0.12 | 0.08 | 0.29 | 0.93 | 0.12 |
| centroid | 0.22 | 0.05 | 0.11 | 0.21 | 0.50 | 0.34 | 0.85 | 0.13 |
| logistic regression | 0.39 | 0.08 | 0.12 | 0.10 | 0.50 | 0.32 | 0.85 | 0.00 |

Outside `by-person`, every learned arm is weak on benchmark questions: of
the templates with at least 20 positives, none but `by-person` reaches F1
0.4 in any of the four configurations, and on `status-latest` the
regex map (0.53) is ahead of every embedding arm. The masked text scores
higher than the raw text mainly through `by-person`, because masking turns
"I" and names into the same `<PERSON>` token. The benchmarks do not exercise
`locate` or `exact-identifier` (1 and 2 positives).

## Round 2: automatic masking and parity-preserving designs

`designs.py` keeps the regex six-type decision as it is, so six-type
behaviour on the benchmarks is unchanged by construction, and studies a
template router as a layer on top. A template that fires on a benchmark
question would change that question's retrieval plan, so every design is
reported with two numbers: template micro F1 on the private real-ask test
split (kept private), and the **fire rate**, the share of the 4,273
distinct benchmark questions on which at least one template other than
`keyword-lookup` (the default plan) fires. Everything is fitted inside the
private set's exemplar split; benchmark questions are only scored.

- `automask.py`: a deterministic masker (regexes and cheap heuristics) for
  URLs, paths, PR/issue numbers, hashes, versions, plan codes, code symbols,
  time phrases, numbers, a short list of public products and model names,
  and optionally capitalised mid-sentence words as people. First-person
  words are kept.
- `prep_texts.py`: writes raw, hand-masked and auto-masked text for the
  real asks and the benchmark questions, for `./embed`.
- Designs: the learned arms unconstrained; per-template precision targets
  on out-of-fold scores (confidence gating); out-of-distribution gates that
  silence the whole router (mean cosine to the 5 nearest exemplar-split
  records, cosine to their centroid, and an abstain classifier of real asks
  against the hand-written exemplar table in `internal/qa`), each at a
  quantile of the exemplar records' own out-of-fold scores; templates only
  when the regex type is `default`; a lexical gate (a template fires only
  when a cue word or placeholder for it is present); and combinations.

```bash
go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model potion-base-32m \
    -exemplars internal/qa/embed_exemplars.go -out "$WORK/vec_potion-base-32m-exemplars.jsonl"
python3 prep_texts.py --release "$RELEASE" --bench "$WORK/bench_all.jsonl" --out "$WORK" \
    --router-table "$WORK/vec_potion-base-32m-exemplars.jsonl"
for m in potion-base-32m potion-base-8m; do
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m -in "$WORK/real_texts.jsonl" \
      -fields question,masked,masked_prev,auto,autonames -regex-field question -out "$WORK/vec_$m-real.jsonl"
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m -in "$WORK/bench_texts.jsonl" \
      -fields question,auto,autonames -regex-field question -out "$WORK/vec_$m-bench.jsonl"
  go run -tags sqlite_fts5 ./benchmarks/router_bakeoff/embed -model $m -in "$WORK/router_table_texts.jsonl" \
      -fields question,auto,autonames -regex-field question -out "$WORK/vec_$m-routertable.jsonl"
done
python3 designs.py --work "$WORK" --release "$RELEASE" --bench "$WORK/bench_all.jsonl" --out "$WORK/results"
```

### Benchmark fire rates (potion-base-32m, raw text)

Share of the 4,273 distinct benchmark questions whose plan a design would
change (n = 500 / 1,974 / 1,799):

| design | pooled | LongMemEval | LoCoMo | BEAM |
|---|---:|---:|---:|---:|
| logistic regression, unconstrained | 78.2% | 74.8% | 84.8% | 72.0% |
| centroid, unconstrained | 88.3% | 89.2% | 92.8% | 83.0% |
| kNN k=10, unconstrained | 92.8% | 96.6% | 93.0% | 91.4% |
| logistic, templates only when regex type is default | 53.9% | 36.0% | 61.8% | 50.1% |
| logistic + lexical gate | 50.2% | 31.0% | 77.7% | 25.5% |
| logistic + nearest-exemplar distance gate (keeps 95% of exemplars) | 9.0% | 3.8% | 3.4% | 16.7% |
| logistic + distance gate 95% + lexical gate + regex default | 3.3% | 1.2% | 2.9% | 4.4% |
| logistic + abstain classifier 95% + lexical gate + regex default | 2.0% | 0.6% | 0.7% | 3.8% |

`by-person` is what fires most on the benchmarks (their questions are
about "I"); unconstrained routers fire on most benchmark questions, and
only the out-of-distribution gates bring the rate to a few percent.
Masking benchmark text automatically makes it look more like the real asks
to these gates (the same distance gate fires on 35% of auto-masked
benchmark questions), so the gate should read raw text.
