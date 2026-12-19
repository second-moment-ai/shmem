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

### How the LongMemEval harness retrieves

`SHMEM_BENCH_RETRIEVAL` picks how each question's facts are chosen. The
answer prompt, the answering model and the judge are the same in every mode:

| mode | facts come from | budget |
|---|---|---|
| `direct` (default) | `db.Recall`, no ranking stages | the harness's: `max_facts`, or per question type with `SHMEM_BENCH_TYPE_BUDGETS=1` |
| `pipeline` | `qa.Pipeline.Ask`, with its ranking stages (rerank, fold repeats, identifier and session links) | the harness's, so the ranking is the only difference from `direct` |
| `pipeline-own-budget` | `qa.Pipeline.Ask` | the pipeline's own, from the question's shape, as `shmem ask` routes it |

`direct` is what every published number before 2026-12 used. Only the
pipeline modes measure the ranking stages: `db.Recall` never runs them.
`SHMEM_QA_*` settings shape the pipeline modes as they would `shmem ask`.
`TestLoCoMoBenchmark` takes the same setting. There, `direct` sends a
conversation's every fact when it has 1,000 or fewer, and 50 otherwise; and
`LOCOMO_MAX_TOKENS` sets the answer model's output budget (default 2048).
One difference from the product remains: `Pipeline.Ask` cuts each fact to
its size limit in its own context, and the harness formats the facts whole.

Every result file records its mode under `retrieval` (a file without one
predates the field and was `direct`), and a run will not resume across a mode
change. Each answered question also records `context_facts` and
`context_chars`, the size of the fact context its prompt carried: the context
is nearly all of the prompt, so these track input cost per question (about
four characters to a token) where modes send very different amounts.

`TestLMEPipelineRetrievalCompare` compares the modes without a model: it asks
every question through `direct` and through the pipeline against the same
store and reports, by question type, how much of the gold evidence reaches the
context each way and how many facts each sends. It takes about a minute and a
half on `longmemeval_s_cleaned`:

```bash
SHMEM_BENCH_PIPELINE_COMPARE=1 SHMEM_BENCH_TYPE_BUDGETS=1 \
  LONGMEMEVAL_PATH=../data/longmemeval/longmemeval_s_cleaned.json \
  go test -tags sqlite_fts5 -run TestLMEPipelineRetrievalCompare -v -timeout 0 ./benchmarks/
```

The pipeline arm uses the harness's budget, or its own with
`SHMEM_BENCH_RETRIEVAL=pipeline-own-budget`.

### LoCoMo evidence recall (no model)

`TestLoCoMoEvidenceRecall` measures retrieval alone: for each LoCoMo question,
how much of its annotated evidence reaches the context the production ask path
builds. It needs no API key and makes no model calls, so a full run over all
ten conversations takes about 30 seconds.

It builds one store per conversation (one fact per turn, tagged with its
session in `session_id`), runs `qa.Pipeline.Ask` on every question with a stub
LLM, and writes one JSON line per question: its evidence turns, the turns in
the context in relevance order, recall at the budget Ask chose, recall within
the 10, 25, 50 and 100 most relevant turns, and retrieval time. Relevance
order is the order of `Result.FactIDs`, not the order of the prompt, which
`qa.FormatContext` renders by date, then session; so `evidence_ranks` and
recall@k describe the ranking, not positions in the prompt.

Retrieval is hybrid, as in production. `go test` normally leaves the
embedding index off, so when neither `SHMEM_EMBED_MODEL` nor
`SHMEM_EMBED_PROVIDER` is set the test turns on the production default
embedder (`potion-retrieval-32M`, fetched before the run if it is not
cached). If the configured embedder cannot be fetched, loaded or used, the
test fails rather than quietly measuring keyword-only retrieval. Set
`SHMEM_EMBED_MODEL=off` for a keyword-only run. The package's `TestMain` lifts
the per-recall embedding budget, so every fact is embedded before it is
measured.

The test measures whatever the environment configures, so an arm is just a
set of `SHMEM_QA_*` or `SHMEM_EMBED_*` settings and a name:

```bash
export LOCOMO_PATH=/path/to/locomo10.json LOCOMO_EVIDENCE_OUT=$PWD/out/evidence
LOCOMO_EVIDENCE_RUN=baseline \
  go test -tags sqlite_fts5 -run TestLoCoMoEvidenceRecall -v -timeout 0 ./benchmarks/
SHMEM_QA_MAX_FACTS=50 LOCOMO_EVIDENCE_RUN=max-facts-50 \
  go test -tags sqlite_fts5 -run TestLoCoMoEvidenceRecall -v -timeout 0 ./benchmarks/
python3 benchmarks/compare_evidence_runs.py out/evidence/baseline.jsonl out/evidence/max-facts-50.jsonl
```

Each run writes `<run>.jsonl` and `<run>.meta.json`, which records the
dataset's SHA-256, the embedder in use, and the `SHMEM_QA_*` and
`SHMEM_EMBED_*` settings in the environment (names that look like credentials
are left out). Other `SHMEM_*` settings do not change what is measured and are
not recorded. Give absolute
paths: `go test` runs in `./benchmarks/`, and relative ones resolve there.
`compare_evidence_runs.py` pairs two runs by question and prints the mean
per-question difference for each metric, overall and per category, with a 95%
percentile bootstrap interval (10,000 resamples, fixed seed). It also counts
questions whose context is identical in both runs.

**Runs are deterministic.** Retrieval breaks ranking ties by fact ID, so the
LoCoMo loader derives each fact's ID from its conversation and position
instead of drawing a random one. Every field but `retrieval_ms` is then the
same on every run of the same code, settings and dataset. Tie order is not
negligible: in a keyword-only run, deriving the IDs from a different name
moved recall from 88.54% to 88.19%, with no change to the code that ranks. On
the published `locomo10.json`, default (hybrid) retrieval scores 87.80% recall
over 1,536 questions, and keyword-only retrieval 88.81%.

Reading the numbers:

- **Categories** are LoCoMo's integers: 1 multi-hop, 2 temporal, 3
  open-domain, 4 single-hop. Category 5 (adversarial, questions with no answer
  in the conversation) is excluded, as in the answer-scoring LoCoMo tests.
  That leaves 1,540 questions, of which 4 have no evidence and are not scored.
  The numbering follows the dataset (category 4 holds 841 questions, all
  single-hop). `loadLocomoQueries`, used by `TestLOCOMOBenchmark`, labels the
  same integers differently (1 `single_hop`, 3 `multi_hop`, 4 `open_domain`),
  and the published benchmark tables carry those labels; read its per-category
  output by number, not by name.
- **Some evidence IDs are malformed.** The harness normalizes them: entries
  holding several IDs (`"D8:6; D9:17"`, `"D9:1 D4:4 D4:6"`) are split, padded
  or mistyped IDs are repaired (`"D30:05"` to `D30:5`, `"D:11:26"` to
  `D11:26`), and repeats are counted once. A line whose list changed keeps
  the dataset's under `evidence_raw`. Three IDs still match no stored turn
  (`"D"`, and two turns that do not exist); they count as missed in every
  run, which caps recall slightly below 100%, and each line lists them under
  `evidence_missing`.
- **Image turns are stored without their captions.** A turn that shares a
  photo is stored as its text alone; the dataset's `blip_caption` is dropped,
  so a question answered by what a photo shows can retrieve the right turn
  without the content that answers it.
- **Session tags do not change baseline retrieval.** Every question's context
  is identical with and without `session_id`, keyword-only and hybrid. The tags matter only to
  features that read session structure. The answer-scoring LoCoMo tests leave
  them off, because `qa.FormatContext` groups the context by session and the
  tags would change their prompts.
