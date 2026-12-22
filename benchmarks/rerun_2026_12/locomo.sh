#!/usr/bin/env bash
# LoCoMo answer accuracy, end to end, for the 2026-12 rerun.
#
# Each model answers all 1,540 non-adversarial questions from the facts the
# QA pipeline picks at its own budget (SHMEM_BENCH_RETRIEVAL=pipeline-own-budget),
# judged by Claude Sonnet 5 as on LongMemEval. One control re-runs Claude Haiku
# 5.5 on the old direct path, which sends every fact of a conversation.
#
# Providers run side by side; models within a provider run one after another.
# Usage: bash benchmarks/rerun_2026_12/locomo.sh   (from the repo root)
# Needs LOCOMO_PATH and the provider keys in the environment.
set -u
cd "$(dirname "$0")/.."
OUT=$PWD/results/locomo_2026_12
LOGS=$PWD/rerun_2026_12/logs
mkdir -p "$OUT" "$LOGS"

export SHMEM_EMBED_PROVIDER=potion SHMEM_EMBED_MODEL=potion-retrieval-32M
export SHMEM_TEST_JUDGE_PROVIDER=anthropic SHMEM_TEST_JUDGE_MODEL=claude-sonnet-5

# run <name> <provider> <model> <max_tokens> <concurrency> <retrieval>
run() {
  local name=$1 provider=$2 model=$3 maxtok=$4 conc=$5 retrieval=$6
  local file=$OUT/$name.json
  if [ -s "$file" ]; then echo "skip $name (done)"; return; fi
  SHMEM_BENCH_RETRIEVAL=$retrieval SHMEM_QA_PROVIDER=$provider SHMEM_QA_MODEL=$model \
  LOCOMO_MAX_TOKENS=$maxtok LOCOMO_CONCURRENCY=$conc LOCOMO_OUTPUT=$file \
    go test -count=1 -tags sqlite_fts5 -run 'TestLoCoMoBenchmark$' -v -timeout 0 . \
    > "$LOGS/locomo.$name.log" 2>&1
  echo "$name exited $? $(grep -o 'Overall accuracy: .*' "$LOGS/locomo.$name.log")"
}

anthropic() {
  run claude-haiku-5-5        anthropic claude-haiku-5-5  4096 8 pipeline-own-budget
  run control-haiku-5-5-direct anthropic claude-haiku-5-5 4096 4 direct
  run claude-sonnet-5-5       anthropic claude-sonnet-5-5 4096 8 pipeline-own-budget
  run claude-fable-5-2        anthropic claude-fable-5-2  4096 8 pipeline-own-budget
  run claude-opus-5           anthropic claude-opus-5     4096 8 pipeline-own-budget
}
gemini()    { run gemini-helium   gemini     gemini-helium      16384 4 pipeline-own-budget; }
glm()       { run glm-5.3-flash   openrouter z-ai/glm-5.3-flash 16384 6 pipeline-own-budget; }
ergo()      { run amazon-ergo-1.0 openrouter amazon/ergo-1.0    16384 6 pipeline-own-budget; }

anthropic & gemini & glm & ergo &
wait
echo "all done"
