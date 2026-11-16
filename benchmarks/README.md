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

Fetch from the authors' **current** release, `longmemeval-cleaned`. Their
README has pointed there since 2025-09:

> **[2025/09]** We have further cleaned up the history sessions to prevent
> interference on answer correctness.

There are two corpora in it, and the difference is most of what a score means:

| corpus | size | haystack | what a score tells you |
|---|---|---|---|
| `longmemeval_oracle.json` | 15 MB | ~2 sessions per question, evidence only | near-ceiling for any retriever; this is what the model leaderboard uses, deliberately, to hold retrieval constant so the reader is the only variable |
| `longmemeval_s_cleaned.json` | 265 MB | ~48 sessions, ~494 turns per question | the corpus the paper reports on, and what every published shmem retrieval number uses |

Both are fetched by default. When `LONGMEMEVAL_PATH` is unset the harness
prefers the long-haystack corpus, so a machine holding both does not quietly
measure the easy one.

**Never quote a LongMemEval number without naming its corpus.** Every run
prints the corpus it loaded and its SHA-256, and every result file embeds the
same under a `corpus` key:

```
Corpus: longmemeval_s_cleaned.json  [../data/longmemeval/longmemeval_s_cleaned.json]
  sha256     d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442
  matches    upstream longmemeval_s_cleaned
  questions  500
  haystack   23867 sessions, 246750 turns (47.7 sessions, 494 turns per question)
```

#### The retired 2024 corpus

The older repo, `xiaowu0162/longmemeval`, still serves a `longmemeval_s` that
the authors have since replaced. Against `_s_cleaned` it carries 623 extra
empty sessions — inert, since `buildDBForItem` inserts per turn — plus **15
distractor sessions the authors removed for interfering with answer
correctness**.

Those 15 are not cosmetic. Measured end to end on the 14 questions they touch,
three replicates each, deterministic every time:

| corpus | correct |
|---|---|
| `_s_cleaned` (current) | 11/14 |
| `_s` (retired) | 8/14 |

Three questions, which is 0.6 points on the full 500 — and the retired corpus
scores **worse**, so a run against it looks merely weaker rather than broken.
That is exactly the kind of difference nobody chases down, which is why the
harness names the digest and says so outright:

```
  matches    longmemeval_s (2024-10 release, superseded by longmemeval_s_cleaned)
  WARNING    this corpus was RETIRED by its authors. Numbers from it are
             not comparable to published shmem results.
```

The oracle file is byte-identical in both repos, so the leaderboard is
unaffected.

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

### Retrieval replay (no model)

`TestRetrievalReplay` answers "did the gold evidence reach the reader?"
without calling a model. For each question it builds the conversation's store
one fact per turn and runs `qa.Pipeline.Ask` with a reader that returns a
constant, so every retrieval step Ask ships with runs as in production. It
writes one JSON line per question: the turns the reader would see, in prompt
order, the gold evidence turns, and their intersection. Runs are
deterministic: fact ids are derived from the turn, so ranking ties break the
same way every time.

```bash
REPLAY_BENCH=lme    REPLAY_OUTPUT=/tmp/replay-lme.jsonl    go test -tags sqlite_fts5 -run '^TestRetrievalReplay$' -v -timeout 0 ./benchmarks/
REPLAY_BENCH=locomo LOCOMO_PATH=locomo10.json              go test -tags sqlite_fts5 -run '^TestRetrievalReplay$' -v -timeout 0 ./benchmarks/
REPLAY_BENCH=beam   BEAM_PATH=data/beam/100K.labeled.jsonl go test -tags sqlite_fts5 -run '^TestRetrievalReplay$' -v -timeout 0 ./benchmarks/
```

BEAM needs a bucket exported with its evidence labels:
`python3 -I scripts/export-beam.py data/beam --buckets 100K --suffix .labeled`.
The other knobs (`REPLAY_LIMIT`, `REPLAY_IDS`, `SHMEM_QA_MAX_FACTS`) and the
record format are documented at the top of `retrieval_replay_test.go`.

`REPLAY_TRACE` sets how much of Ask's retrieval trace (`qa.AskTrace`) each
record carries: `summary` (the default) adds compact fields derived from it,
such as the resolved budget, the time filter, a summary of each recall, and
whether each returned fact was ranked by an index or only padded in by the
full-scan floor (`returned_kind`, `returned_ranked_turns`), and where each
gold turn sits in the served recall's final ranking
(`evidence_rank_in_final`); `full` also embeds the whole trace under `trace`;
`off` leaves it out. The trace does not change what is retrieved. The fields
are documented in `retrieval_replay_trace_test.go`.
