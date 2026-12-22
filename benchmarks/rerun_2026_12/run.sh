#!/usr/bin/env bash
# The 2026-12 LongMemEval rerun: every current model on both corpora, with
# retrieval through qa.Pipeline.Ask at the pipeline's own budgets
# (SHMEM_BENCH_RETRIEVAL=pipeline-own-budget), plus a direct-retrieval
# control. Each config is split into `go test` processes that run in parallel:
# one per provider, whose models run one after another, except OpenRouter,
# where each model has its own rate limit and gets its own process.
# Rerunning resumes every shard where it stopped.
#
#   benchmarks/rerun_2026_12/run.sh             # everything
#   benchmarks/rerun_2026_12/run.sh lme_s       # only shards matching lme_s
#   benchmarks/rerun_2026_12/run.sh openrouter  # only the OpenRouter shards
set -euo pipefail
cd "$(dirname "$0")/../.."

DATA="${LONGMEMEVAL_DIR:-$(pwd)/data/longmemeval}"
HERE="$(pwd)/benchmarks/rerun_2026_12"
SHARDS="$HERE/.shards"
LOGS="$HERE/logs"
mkdir -p "$SHARDS" "$LOGS"

corpus_for() {
  case "$1" in
    *lme_s*) echo "$DATA/longmemeval_s_cleaned.json" ;;
    *) echo "$DATA/longmemeval_oracle.json" ;;
  esac
}

run_shard() { # config retrieval
  local cfg="$1" retrieval="$2" name
  name="$(basename "$cfg" .json)"
  SHMEM_BENCH_RETRIEVAL="$retrieval" STUDY_CONFIG="$cfg" \
    LONGMEMEVAL_PATH="$(corpus_for "$name")" \
    SHMEM_EMBED_PROVIDER=potion SHMEM_EMBED_MODEL=potion-retrieval-32M \
    SHMEM_BENCH_TYPE_BUDGETS=1 \
    go test -tags sqlite_fts5 -run 'TestLongMemEvalStudy$' -v -timeout 0 ./benchmarks/ \
    >"$LOGS/$name.log" 2>&1 || echo "shard $name exited $?" >&2
}

# Split one config into shards: one per provider, one per OpenRouter model.
split() {
  python3 - "$1" "$SHARDS" <<'EOF'
import json, os, sys
src, out = sys.argv[1], sys.argv[2]
cfg = json.load(open(src))
by = {}
for m in cfg["models"]:
    key = m["provider"]
    if key == "openrouter":
        key += "." + m["name"]
    by.setdefault(key, []).append(m)
stem = os.path.basename(src)[:-5]
for prov, models in by.items():
    path = os.path.join(out, f"{stem}.{prov}.json")
    json.dump(dict(cfg, models=models), open(path, "w"), indent=2)
    print(path)
EOF
}

filter="${1:-}"
for cfg in "$HERE"/*.json; do
  name="$(basename "$cfg" .json)"
  retrieval=pipeline-own-budget
  [[ "$name" == control_* ]] && retrieval=direct
  for shard in $(split "$cfg"); do
    [[ -n "$filter" && "$(basename "$shard")" != *"$filter"* ]] && continue
    run_shard "$shard" "$retrieval" &
  done
done
wait
grep -h "accuracy=" "$LOGS"/*.log || true
