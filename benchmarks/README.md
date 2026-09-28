# Benchmark harness

Accuracy and retrieval benchmarks that exercise shmem in-process, plus the
Python scripts that turn a study run into the published benchmarks page.

This is the only harness. An earlier Python suite that drove shmem as a black
box was retired before publication.

## Datasets

Benchmark corpora are **third-party datasets with their own licenses**, so we
do not commit them. Fetch them once:

```bash
scripts/fetch-datasets.sh
```

That downloads LongMemEval (MIT, © 2024 Di Wu) to `data/longmemeval/` — the
path every test already looks for — and writes the upstream license alongside
it. LoCoMo is not fetched automatically; see the script output.

Every test skips cleanly when its dataset is missing, so this is only needed if
you are actually running the benchmarks:

```
--- SKIP: TestLongMemEval (0.00s)
    longmemeval_test.go:414: LongMemEval dataset not found. Set LONGMEMEVAL_PATH.
```

Override the location with `LONGMEMEVAL_PATH` or `LOCOMO_PATH` if you keep the
corpora elsewhere.

## Results

Benchmark runs write to `benchmarks/results/`. The published leaderboard results
are committed; everything else is generated and gitignored.

**Result files capture prompts and model answers verbatim.** A run against a
real memory store therefore writes that store's contents to disk in readable
form — check what is in a result file before sharing or committing one.

## Running

Most benchmarks are gated behind an environment variable so `go test ./...` stays
fast and free. Each test names its own gate in the skip message:

```bash
go test -run TestLongMemEval -v -timeout 60m ./benchmarks/
SHMEM_TEST_SCALE_BENCH=1 go test -run TestScale -v -timeout 60m ./benchmarks/
```

The multi-model leaderboard is a separate, longer run: see
`run_study_refresh.sh`, which shards `study_config_refresh_2026_09.json` across
parallel `go test` processes and writes to `results/study_2026_09_refresh/`.
The published page is regenerated from that output with
`gen_benchmarks_tables.py` and `assemble_benchmarks_page.py`.
