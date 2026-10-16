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
    longmemeval_test.go:429: LongMemEval dataset not found. Run scripts/fetch-datasets.sh, or set LONGMEMEVAL_PATH.
```

Override the location with `LONGMEMEVAL_PATH` or `LOCOMO_PATH` if you keep the
corpora elsewhere.

### Which LongMemEval corpus

There are two, and the difference is most of what a score means:

| corpus | size | haystack | what a score tells you |
|---|---|---|---|
| `longmemeval_oracle.json` | 15 MB | ~2 sessions per question, evidence only | near-ceiling for any retriever; useful as a smoke test |
| `longmemeval_s.json` | 265 MB | ~50 sessions, ~494 turns per question | the corpus the paper reports on, and the one every published shmem number uses |

Both are fetched by default. When `LONGMEMEVAL_PATH` is unset the harness
prefers `_s`, so a machine holding both does not quietly measure the easy one.

**Never quote a LongMemEval number without naming its corpus.** To make that
hard to get wrong, every run prints the corpus it loaded and its SHA-256, and
every result file embeds the same under a `corpus` key:

```
Corpus: ../data/longmemeval/longmemeval_s.json
  sha256     08d8dad4be43ee2049a22ff5674eb86725d0ce5ff434cde2627e5e8e7e117894
  matches    upstream longmemeval_s
  questions  500
  haystack   25112 sessions, 246930 turns (50.2 sessions, 494 turns per question)
```

`matches upstream <name>` means the bytes are identical to what HuggingFace
publishes. If it instead says the corpus matches no published upstream, the
numbers from that run are not comparable to anyone else's — including ours.

That check exists because of a real incident: a locally modified copy of `_s`
was used from 2026-02 to 2026-10. Diffing it against upstream showed it had
623 empty (zero-turn) sessions dropped, which is inert — `buildDBForItem`
inserts per turn, so a zero-turn session contributes no facts — plus **15
non-empty distractor sessions removed from 14 questions**, by a step nobody
kept. On those 14 questions, retrieval returns a different mix of distractors
(24–48 of 50 facts shared) but **identical gold-evidence recall**, so the
evidence reaching the reader was unchanged. The harness now runs on upstream
bytes and records the digest so this cannot recur silently.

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
