# Router labels: benchmark questions

A test set for question routers. Every LongMemEval, LoCoMo and BEAM question
carries the type today's regex classifier gives it (`qa.DefaultRouter`), and
a stratified sample of 600 (200 per benchmark) carries hand labels: which of
eight question templates it matches, the time window it states, and whether
it holds several questions (`compound`). These
are test items only; none of them may be used as a router exemplar.

## Files

| file | what it holds |
|---|---|
| `questions.jsonl` | one record per question: `id`, `benchmark`, `category` (the benchmark's own), `regex_type`, `sampled`, `dup_of` (when the text repeats an earlier question of the same benchmark); sampled records add `templates`, `time_window` and `compound` |
| `labels.jsonl` | the hand labels for the 600 under `GUIDELINE.md` (v1), by id (the source `questions.jsonl` merges in) |
| `labels_v1_relabel60.jsonl` | the second, blind labelling of 60 of them under v1, for the self-agreement check |
| `GUIDELINE.md` | the template definitions and tie rules the labels follow (v1) |
| `labels_v0.jsonl`, `labels_v0_relabel60.jsonl`, `GUIDELINE_v0.md` | the first labels, their blind second pass, and the guideline they followed (v0, superseded); kept for diffing |
| `../router_labels_test.go` | computes `regex_type`, draws the sample, merges the labels |

Question text is not committed. The datasets are fetched by
`scripts/fetch-datasets.sh` into the gitignored `data/` folder, and the test
joins text to ids at run time:

```bash
cd benchmarks
SHMEM_ROUTER_LABELS=check go test -tags sqlite_fts5 -run TestRouterLabels .   # recompute and compare
SHMEM_ROUTER_LABELS=write go test -tags sqlite_fts5 -run TestRouterLabels .   # rewrite questions.jsonl
SHMEM_ROUTER_LABELS_TEXT=/tmp/sample.jsonl SHMEM_ROUTER_LABELS=check \
  go test -tags sqlite_fts5 -run TestRouterLabels .                          # also write the 600 with text, locally
```

`SHMEM_DATA_DIR` points at another dataset root (default `../data`).
`check` fails when a change to the regex lists moves a question's type,
which also changes the draw; `labels.jsonl` then reports labels for ids
outside the sample.

## Ids and sources

- LongMemEval: `longmemeval:<question_id>`. The oracle and `_s_cleaned`
  files hold the same 500 questions; the test reads whichever it finds
  first. Category is `question_type`.
- LoCoMo: `locomo:<sample_id>:q<index in qa>` from `locomo10.json`.
  Category is the integer category under the names the LoCoMo harness uses
  (1 single_hop, 2 temporal, 3 multi_hop, 4 open_domain, 5 adversarial).
- BEAM: `beam:<bucket>:<conversation_id>:q<index>` from the 100K, 500K and
  1M exports. Category is the question's `type`.

## Sampling

Per benchmark, over questions whose text is not a duplicate, strata are
(regex type, category). Each stratum is shuffled by a PCG generator seeded
with (20261119, benchmark index: LongMemEval 0, LoCoMo 1, BEAM 2). Then:

1. Each non-default regex type (self, preference, temporal, aggregative,
   knowledge-update) gets min(20, available) questions, round-robin across
   its categories.
2. Every stratum still empty in the sample gets one question, largest
   stratum first.
3. The remaining places go to strata in proportion to what each has left
   (largest remainder).

No benchmark question matches the `self` patterns ("who am I", "know about
me"), so that type has no sample. LongMemEval and LoCoMo have fewer than 20
knowledge-update questions, so all of them are in.

## Counts

| benchmark | questions | distinct text | sampled |
|---|---:|---:|---:|
| LongMemEval | 500 | 500 | 200 |
| LoCoMo | 1986 | 1974 | 200 |
| BEAM | 1800 | 1799 | 200 |

Regex type, all questions and sample:

| regex_type | LME all | LME sample | LoCoMo all | LoCoMo sample | BEAM all | BEAM sample |
|---|---:|---:|---:|---:|---:|---:|
| default | 236 | 72 | 1448 | 99 | 1227 | 88 |
| temporal | 110 | 46 | 253 | 35 | 237 | 34 |
| aggregative | 108 | 45 | 191 | 32 | 162 | 29 |
| preference | 33 | 24 | 84 | 24 | 148 | 29 |
| knowledge-update | 13 | 13 | 10 | 10 | 26 | 20 |
| self | 0 | 0 | 0 | 0 | 0 | 0 |

## Labels, v1

The labels were made again under guideline v1, the current template rules.
The v0 labels are kept. Main changes: multi-label is liberal (every template
whose plan would help); `keyword-lookup` is the plan for a topical question
that no intent template covers, not only a bare keyword string;
`recent-activity` covers activity in a stated or recent window even with a
topic; `prior-decision` covers plans, settings and findings; `time_window` is
`{phrase, explicit}` and vague words such as "recently" and, for a present
state, "currently" are windows. `GUIDELINE.md` lists every change.

Benchmark questions have no asking time in these labels, so `time_window`
carries no `start`/`end`. LongMemEval gives each question a `question_date`
and BEAM messages carry time anchors, so they could be computed; LoCoMo gives
session dates only.

Templates in the sample, v0 against v1 (a question can have several):

| template | LME v0 | LME v1 | LoCoMo v0 | LoCoMo v1 | BEAM v0 | BEAM v1 | all v0 | all v1 |
|---|---:|---:|---:|---:|---:|---:|---:|---:|
| `recent-activity` | 0 | 28 | 0 | 27 | 1 | 9 | 1 | 64 |
| `keyword-lookup` | 0 | 22 | 0 | 1 | 0 | 3 | 0 | 26 |
| `prior-decision` | 1 | 1 | 3 | 9 | 6 | 12 | 10 | 22 |
| `procedure` | 5 | 5 | 0 | 0 | 25 | 25 | 30 | 30 |
| `locate` | 0 | 0 | 0 | 0 | 0 | 1 | 0 | 1 |
| `status-latest` | 39 | 39 | 24 | 24 | 31 | 31 | 94 | 94 |
| `by-person` | 176 | 176 | 199 | 199 | 171 | 171 | 546 | 546 |
| `exact-identifier` | 0 | 0 | 0 | 0 | 2 | 2 | 2 | 2 |
| no template | 22 | 0 | 1 | 0 | 10 | 6 | 33 | 6 |

Under v1, 6 of 600 match no template (questions memory cannot answer, or
broad summaries). 369 (62%) match only `by-person`, because LongMemEval and
BEAM are written in the first person and every LoCoMo question names a
speaker. 231 match a template other than `by-person`: 94 LongMemEval, 60
LoCoMo, 77 BEAM. `keyword-lookup` is rare (26) because `by-person` is on
nearly every question and, as in the source labels, `keyword-lookup` is left
off when an intent template is present; this rule is the least stable one
(see self-agreement). `locate` and `exact-identifier` remain almost absent.
A time window appears in 115 questions (67 explicit), 7 are compound, and
the median question carries one template.

Regex type against template, sample, v1 (rows are regex types, cells count
questions with that template):

| regex_type (n) | recent | keyword | decision | procedure | locate | status | person | identifier | none |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| default (259) | 37 | 19 | 14 | 9 | 1 | 20 | 223 | 1 | 3 |
| temporal (115) | 5 | 3 | 3 | 2 | 0 | 16 | 109 | 0 | 1 |
| aggregative (106) | 18 | 4 | 2 | 2 | 0 | 22 | 99 | 0 | 2 |
| preference (77) | 3 | 0 | 1 | 17 | 0 | 0 | 76 | 1 | 0 |
| knowledge-update (43) | 1 | 0 | 2 | 0 | 0 | 36 | 39 | 0 | 0 |

`status-latest` is spread over every regex type: 36 of its 94 are regex
knowledge-update. `recent-activity` is mostly typed default or aggregative,
not temporal: the regex temporal type catches questions that ask *for* a
time, which v1 does not count as a window.

## Self-agreement, v1

The same 60 questions as the v0 check were labelled a second time from the
question text and `GUIDELINE.md` alone, by a fresh agent session of the same
model with no view of the first labels. Both passes are one model's reading,
so this measures how well the guideline pins the labels down, not agreement
between people.

| template | agreement | first pass positive | second pass positive |
|---|---:|---:|---:|
| `recent-activity` | 57/60 | 8 | 5 |
| `keyword-lookup` | 15/60 | 1 | 46 |
| `prior-decision` | 57/60 | 2 | 5 |
| `procedure` | 59/60 | 2 | 3 |
| `locate` | 60/60 | 0 | 0 |
| `status-latest` | 58/60 | 10 | 12 |
| `by-person` | 58/60 | 59 | 57 |
| `exact-identifier` | 60/60 | 0 | 0 |

The template set matched exactly on 12 of 60; the time window's presence on
55 of 60, and `compound` on 60 of 60. Nearly all the disagreement is
`keyword-lookup`: the second pass added it to topical questions that carry
`by-person`, reading the tie rule as "a person filter alone would miss the
topic", where the first pass left it off. Leaving `keyword-lookup` aside, the
sets matched on 49 of 60. The first labels are kept. Until the rule for
`keyword-lookup` next to `by-person` is settled, results on that template
should be read as resting on one choice. Templates with few or no positives
in the 60 agree by construction.
