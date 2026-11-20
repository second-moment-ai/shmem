# Router labels: benchmark questions

A test set for question routers. Every LongMemEval, LoCoMo and BEAM question
carries the type today's regex classifier gives it (`qa.DefaultRouter`), and
a stratified sample of 600 (200 per benchmark) carries hand labels: which of
eight question templates it matches, and the time window it states. These
are test items only; none of them may be used as a router exemplar.

## Files

| file | what it holds |
|---|---|
| `questions.jsonl` | one record per question: `id`, `benchmark`, `category` (the benchmark's own), `regex_type`, `sampled`, `dup_of` (when the text repeats an earlier question of the same benchmark); sampled records add `templates` and `time_window` |
| `labels.jsonl` | the hand labels for the 600, by id (the source `questions.jsonl` merges in) |
| `labels_relabel60.jsonl` | the second, blind labelling of 60 of them, for the self-agreement check |
| `GUIDELINE.md` | the template definitions and tie rules the labels follow |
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

Templates in the sample (a question can have several):

| template | LME | LoCoMo | BEAM | all 600 |
|---|---:|---:|---:|---:|
| recent_activity | 0 | 0 | 1 | 1 |
| keyword_lookup | 0 | 0 | 0 | 0 |
| prior_decision | 1 | 3 | 6 | 10 |
| procedure | 5 | 0 | 25 | 30 |
| locate_artefact | 0 | 0 | 0 | 0 |
| status_latest_wins | 39 | 24 | 31 | 94 |
| by_person | 176 | 199 | 171 | 546 |
| exact_identifier | 0 | 0 | 2 | 2 |
| no template | 22 | 1 | 10 | 33 |

33 of 600 (5.5%) match no template. 463 (77%) match none or only
`by_person`, because both LongMemEval and BEAM are written in the first
person and every LoCoMo question names a speaker. 137 (23%) match a
template other than `by_person`: 45 in LongMemEval, 27 in LoCoMo, 65 in
BEAM. `keyword_lookup` and `locate_artefact` never occur, and
`recent_activity` and `exact_identifier` almost never: the benchmarks do
not test those uses. A stated time window appears in 76 questions (31
LongMemEval, 35 LoCoMo, 10 BEAM).

Regex type against template, sample (rows are regex types, cells count
questions with that template):

| regex_type (n) | recent | keyword | decision | procedure | locate | status | person | identifier | none |
|---|---:|---:|---:|---:|---:|---:|---:|---:|---:|
| default (259) | 1 | 0 | 6 | 9 | 0 | 20 | 223 | 2 | 23 |
| temporal (115) | 0 | 0 | 1 | 2 | 0 | 16 | 109 | 0 | 4 |
| aggregative (106) | 0 | 0 | 1 | 2 | 0 | 22 | 99 | 0 | 6 |
| preference (77) | 0 | 0 | 0 | 17 | 0 | 0 | 76 | 0 | 0 |
| knowledge-update (43) | 0 | 0 | 2 | 0 | 0 | 36 | 39 | 0 | 0 |

`status_latest_wins` is spread over every regex type: 36 of its 94 are
regex knowledge-update, and 58 are typed default, temporal or aggregative.
Seven knowledge-update questions are not `status_latest_wins` (they ask
for a past value, such as "before I changed it").

## Self-agreement

60 of the 600 (drawn with Python `random.Random(60)`) were labelled a second
time from the question text alone, without the first labels in view. The
same labeller did both passes in one session, so this measures consistency
with the guideline, not agreement between people.

| template | agreement | first pass positive | second pass positive |
|---|---:|---:|---:|
| recent_activity | 60/60 | 0 | 0 |
| keyword_lookup | 60/60 | 0 | 0 |
| prior_decision | 60/60 | 0 | 0 |
| procedure | 60/60 | 2 | 2 |
| locate_artefact | 60/60 | 0 | 0 |
| status_latest_wins | 58/60 | 10 | 12 |
| by_person | 60/60 | 59 | 59 |
| exact_identifier | 60/60 | 0 | 0 |

The template set matched exactly on 58 of 60, and the time window on 60 of
60. Both disagreements are `status_latest_wins` on present-tense questions
about a changeable state that the first pass left unmarked:
`locomo:conv-42:q130` and `beam:500K:18:q12`. The first labels are kept.
Templates with few or no positives in the 60 have high agreement by
construction; it says nothing about how reliably they would be spotted.
