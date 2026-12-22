# Earlier Claude models on the 2026-12 oracle harness

Every Claude model still served by the API on 2026-12-21 that the main rerun
did not cover, run on the LongMemEval oracle corpus with the same code,
retrieval (`SHMEM_BENCH_RETRIEVAL=pipeline-own-budget`), budgets and judge as
`oracle_batch.json`. Config: `../lineage_oracle.json`; results:
`../../results/study_2026_12_lineage/`. These feed no table on the benchmarks
page; they exist to show how the best available score moved by release date.

| API release | Model | Accuracy |
|---|---|---|
| 2025-10-15 | Claude Haiku 4.5 | 91.0% |
| 2025-11-24 | Claude Opus 4.5 | 95.0% |
| 2026-02-04 | Claude Opus 4.6 | 96.0% |
| 2026-02-17 | Claude Sonnet 4.6 | 94.6% |
| 2026-04-14 | Claude Opus 4.7 | 94.8% |
| 2026-05-28 | Claude Opus 4.8 | 94.8% |
| 2026-06-07 | Claude Fable 5 | 96.0% (5 empty answers) |
| 2026-06-29 | Claude Sonnet 5 | 94.2% |
| 2026-08-28 | Claude Fable 5.1 | 96.2% |
| 2026-09-21 | Claude Opus 5.5 | 97.2% |

The later models (Opus 5, Sonnet 5.5, Haiku 5.5, Fable 5.2, Opus 5.6, Sonnet
5.6) are in `results/study_2026_12_pipeline/`.

Run: `STUDY_CONFIG=benchmarks/rerun_2026_12/lineage_oracle.json` with the
oracle settings from `../run.sh`.
