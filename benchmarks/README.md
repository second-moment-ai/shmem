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

### Reusing the study's stores

Every study run builds one store per question before it asks anything. Set
`STUDY_DB_CACHE=<dir>` to keep those stores between runs instead of building
them into temp dirs that vanish with the test:

    <dir>/<corpus sha256, first 12 hex>/<embedder>/<question_id>/

`<embedder>` is `none` for keyword-only, else `<provider>-<model>` from
`SHMEM_EMBED_PROVIDER` and `SHMEM_EMBED_MODEL`. A question whose store exists
is opened; one that does not is built and left in place. The key is the
corpus and the embedder only, because nothing else changes what is on disk:
fusion mode, the temporal toggle and the retrieval budgets are applied when a
store is opened or queried, so every arm of an ablation shares one set of
stores. The cache changes no result: a run reads the same facts either way, so
result files do not record it. The preflight prints
`Store cache: <dir> (<n> opened, <m> built, <seconds>)`, or
`Store cache: off (temp dirs)`.

A cached store whose fact count does not match its question's turns stops the
run and names the directory to delete. Otherwise delete the cache only to
reclaim space; a different corpus or embedder gets its own subtree. A killed
run can leave `<question_id>.partial-*` directories, which are never read. A
cache inside `benchmarks/results/` is refused, since that tree is committed and
a store holds its haystack verbatim. Keyword-only stores are about 1.2 MB each,
so all 500 questions take about 600 MB.

## Study arms

`TestLongMemEvalStudy` measures one arm per run, chosen by environment flag
and recorded as `arm` in the result file and `arm_mode` in traces. The flags
are mutually exclusive; setting two fails the preflight.

| `arm` | Flag | What fills the context slot |
| --- | --- | --- |
| `retrieval` | (none) | `db.Recall` at a flat `max_facts`, formatted with `qa.FormatContext`, concise prompt, gold question type |
| `no_context` | `SHMEM_TEST_STUDY_NO_CONTEXT=1` | nothing |
| `full_context` | `SHMEM_TEST_STUDY_FULL_CONTEXT=1` | the whole haystack |
| `ask` | `SHMEM_TEST_STUDY_ASK=1` | whatever `qa.Pipeline.Ask` chooses |

### The ask arm

The first three arms assemble the prompt by hand. That keeps `retrieval` a
stable floor, but it means none of them measures what a user's question goes
through. The ask arm answers each question with `qa.Pipeline.Ask` over the
question's store, with the question date as `now` and no explicit
`max_facts`, exactly as `shmem ask` would. Compared with `retrieval`, that
adds:

- the regex question classifier (`qa.ClassifyQuestion`) in place of the
  dataset's gold type;
- the per-type fact budget (synthesis, point and temporal budgets) in place
  of the flat `max_facts`;
- time-window filtering from phrases like "last week", with a fallback to
  unfiltered recall;
- read-time downweighting of low-signal facts, and the filter that drops a
  fact equal to the question;
- the 150k-token context budget, with oversized facts cut to their relevant
  slice;
- `FormatContextFor` and the chat prompt (`concise=false`).

The chat wording asks for a readable answer, not a bare one, so answers carry
preambles. That is the product behaviour being measured; the judge scores the
extracted answer as on every arm. `SHMEM_QA_PROMPT_FILE` applies here too,
since `Ask` builds its prompt through the active prompt set.

Result rows carry `classified_type` (the classifier's verdict) beside
`question_type` (the gold label), and traces carry `classified_type` and
`gold_type` (the gold label mapped to a classifier type), so classifier
accuracy can be read off a run. `budget` is the budget `Ask` resolved; trace
facts are the ones it consulted, with `score_known: false` because `Ask`
returns no scores. Per-question `recall` is the same session-set recall as
the other arms.

The ask arm runs on the sequential and parallel paths only. The Batch API
path submits prebuilt prompts, which `Ask` cannot supply, so `"batch": true`
with the ask arm fails the preflight; so does `SHMEM_TEST_STUDY_CHRONO`,
which reorders hand-assembled facts, and `SHMEM_TEST_STUDY_CHAT_PROMPT`,
which the ask arm already implies.

`Ask` builds the chat prompt (`BuildPrompt` with `concise=false`) where the
hand-assembled arms build the benchmark prompt (`concise=true`). To measure
that one difference on its own, set `SHMEM_TEST_STUDY_CHAT_PROMPT=1` on the
fixed-cap arm: it keeps the gold question type and the flat budget and only
swaps the prompt. Traces record it as `chat_prompt`.

`Ask` also tries a time-filtered recall first when the question carries a
time phrase, and falls back to the plain recall only when the window is
empty; the hand-assembled arms always use the plain recall. To measure that
difference on its own, set `SHMEM_TEST_STUDY_NO_TIME_FILTER=1` on the ask
arm (refused elsewhere): `Ask` keeps its classifier, budget, downweight and
prompt and skips the window. Traces record the switch as `no_time_filter`
and, per question, `time_filtered` when the windowed recall answered.

`Ask` builds the chat prompt (`BuildPrompt` with `concise=false`); the
hand-assembled arms build the benchmark's concise one. The mirror of
`SHMEM_TEST_STUDY_CHAT_PROMPT` for the ask arm is
`SHMEM_TEST_STUDY_CONCISE_PROMPT=1` (refused elsewhere): `Ask` keeps
everything else and builds the concise prompt. Traces record it as
`concise_prompt`.

## Inspecting one question

A result file records the verdict, not the evidence: eight fields per question,
with no question text, no retrieved facts, no prompt and no judge rationale.
When an answer is wrong that is exactly the wrong half to keep.

Set `SHMEM_BENCH_TRACE_DIR` to capture the other half — the question, every
retrieved fact with its rank, score and whether it came from a gold session,
the assembled prompt, the raw answer, and the judge's verdict with its
rationale and how it was reached. One JSON file per question.
`score_combination` is recorded verbatim, so `""` means the default (rank
fusion when the embedding index contributes, max otherwise). An empty answer
with `qa_note: "output budget exhausted"` was cut off, not left blank.

    LONGMEMEVAL_ID_FILE=ids.txt \
    STUDY_OUTPUT_DIR=/tmp/scratch \
    SHMEM_BENCH_TRACE_DIR=/tmp/traces \
      go test -run TestLongMemEvalStudy -v -timeout 0 ./benchmarks/

Tracing **requires** `LONGMEMEVAL_ID_FILE`, and the run refuses to start
without it. Traces hold prompts and answers verbatim, so a 500-question run
would write the whole corpus to disk in readable form — the same hazard the
warning above describes, multiplied by every fact retrieved. Limiting the run
with `max_questions` is not accepted as a substitute: those ids are implicit,
so nobody reviewed what would be written. `SHMEM_BENCH_TRACE_MAX` (default 50)
caps the id list, and a trace directory inside `benchmarks/results/` is refused
unless `SHMEM_BENCH_TRACE_ALLOW_RESULTS=1`, because that tree is committed.

Because a filtered run also requires its own `STUDY_OUTPUT_DIR`, full traces
can only ever appear next to a throwaway result file, never next to a paid
500-question arm.

`benchmarks/traces/` is gitignored.

## Overriding the QA prompt

`SHMEM_QA_PROMPT_FILE` points at a JSON file that replaces some or all of the
QA prompt text, so a prompt variant can be measured without recompiling. It is
a measurement seam in the same sense as `SHMEM_QA_MAX_FACTS`. The file names
eleven components (the shared clauses, the date and knowledge-update lines, and
one template per question shape); any it leaves out keep their compiled text.
`shmem config prompts --defaults` prints all of them in the file format, which
is the seed for a variant, and `shmem config prompts --check FILE` validates
one and prints its digest:

    shmem config prompts --defaults > variant.json
    # edit variant.json
    shmem config prompts --check variant.json
    SHMEM_QA_PROMPT_FILE=variant.json LONGMEMEVAL_ID_FILE=ids.txt \
    STUDY_OUTPUT_DIR=/tmp/scratch \
      go test -run TestLongMemEvalStudy -v -timeout 0 ./benchmarks/

Validation keeps a variant compatible with the answer extractor rather than
judging its wording: unknown keys, a template without `{{question}}` or
`{{context}}`, temporal and aggregative templates without the `Answer: `
marker, a benchmark preference template without `The user would prefer`, and
any placeholder left unresolved are all refused. The study loads the file in
its preflight, before anything is spent, and a malformed file fails the run
rather than falling back to the defaults. `go test` does not read
`~/.shmem/.env`, so export the variable.

Every result file, trace and `_run.json` records `prompt_set`: the file's base
name, a digest of the prompt text (the compiled defaults have one too), and
the keys that differ from the defaults. The digest identifies the text, not the
file: reordering keys or renaming the set does not change it. Results under
different digests are kept out of one leaderboard, and resume refuses a result
file written under other prompts.

## Retrieval budgets

`SHMEM_BENCH_TYPE_BUDGETS=1` selects the accuracy-calibrated per-type table and
`=lean` the cost-calibrated one; otherwise the config's `max_facts` stands. The
resolved policy is printed in the preflight and recorded in every result file
(`budget_mode`, `budget_table`, and a per-question `budget`), so a run's
retrieval configuration can be read off its output rather than inferred from
whichever revision produced it.
