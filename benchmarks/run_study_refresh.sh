#!/usr/bin/env bash
# Shard the 2026-09 LongMemEval refresh across parallel `go test` processes.
#
# Why shard at all: the harness runs a config's models sequentially, and the
# Anthropic Batch API is the long pole — a 25-question batch sat in_progress
# for 25+ minutes during the pilot, and batch latency is not a function of
# batch size. Eight Anthropic models in one config means eight of those waits
# end to end. Sharding puts every batch in flight at once, so total Anthropic
# wall clock is the slowest single batch rather than their sum.
#
# Shards write per-model files into ONE output dir. That is safe (one file per
# model, no shared writes) and it is what makes resume work across shards:
# re-running any shard skips questions already answered, and the persisted
# <model>.json.batch lets a killed shard re-attach to its in-flight batch
# instead of paying for a resubmit.
#
# Usage:
#   ./run_study_refresh.sh            # full 500-question run
#   ./run_study_refresh.sh 25         # 25-question pilot (same output dir)
set -uo pipefail

cd "$(dirname "$0")/.." || exit 1

MAX_Q="${1:-0}"
MASTER="benchmarks/study_config_refresh_2026_09.json"
SHARD_DIR="$(pwd)/benchmarks/.shards"   # absolute: `go test` runs the test
                                       # binary with cwd = the package dir,
                                       # not the repo root
LOG_DIR="$(pwd)/benchmarks/results/study_2026_09_refresh/logs"
mkdir -p "$SHARD_DIR" "$LOG_DIR"

# Shard name -> models, chosen so each shard holds one provider's rate limit
# and the four Anthropic shards keep their batches concurrent.
python3 - "$MASTER" "$SHARD_DIR" "$MAX_Q" <<'PY'
import json, sys, os
master, shard_dir, max_q = sys.argv[1], sys.argv[2], int(sys.argv[3])
cfg = json.load(open(master))
by_name = {m["name"]: m for m in cfg["models"]}
shards = {
    "ant1": ["claude-opus-5", "claude-fable-5-1"],
    "ant2": ["claude-opus-4-8", "claude-opus-4-5"],
    "ant3": ["claude-sonnet-5", "claude-sonnet-4-6"],
    "ant4": ["claude-fable-5", "claude-haiku-4-5"],
    "oai":  ["gpt-6-astra", "gpt-5.6-sol", "gemini-3.8-flash", "gemini-3.1-pro"],
    "or1":  ["kimi-k3", "inkling", "inkling-small", "glm-5.3", "glm-5.3-flash", "glm-5.2"],
    "or2":  ["gemma-4-31b", "gemma-4-26b-a4b", "deepseek-v4-pro",
             "deepseek-v4.1-flash", "qwen3.5-397b", "qwen3.8-max"],
}
covered = {n for names in shards.values() for n in names}
missing = set(by_name) - covered
if missing:
    sys.exit("models in master config but in no shard: %s" % sorted(missing))
unknown = covered - set(by_name)
if unknown:
    sys.exit("models in a shard but not in master config: %s" % sorted(unknown))
for shard, names in shards.items():
    out = dict(cfg)
    out["models"] = [by_name[n] for n in names]
    if max_q:
        out["max_questions"] = max_q
    json.dump(out, open(os.path.join(shard_dir, "%s.json" % shard), "w"), indent=2)
print(" ".join(shards))
PY
[ $? -eq 0 ] || { echo "shard generation failed"; exit 1; }

# The oracle corpus below is deliberate — do not "fix" it to _s.
#
# This study ranks READERS, not the system. The published page says so in its
# Setup ("the comparison isolates reasoning over context rather than retrieval
# quality") and again under Known Limitations ("LongMemEval at 50 facts
# measures reading comprehension over retrieved context. It does not measure
# retrieval on a corpus where the right facts are hard to find — see LoCoMo
# below, where they are").
#
# Oracle is what makes that true: it holds retrieval constant AND perfect, so
# the model column is the only variable. A reader seeing `recall` of exactly
# 1.0000 on all 500 questions is looking at the design working, not at a bug.
#
# An _s run answers a different question, costs roughly 20x more per model, and
# produces a leaderboard not comparable to this one. Set LONGMEMEVAL_PATH
# explicitly if that is what you want.
#
# SHARDS lets a run skip shards whose provider is unavailable — e.g. the
# 2026-09 run continued on the other six while the OpenAI account was out
# of credit, rather than burning hours retrying a 429.
for shard in ${SHARDS:-ant1 ant2 ant3 ant4 oai or1 or2}; do
  STUDY_CONFIG="$SHARD_DIR/$shard.json" \
  LONGMEMEVAL_PATH="${LONGMEMEVAL_PATH:-$(pwd)/data/longmemeval/longmemeval_oracle.json}" \
  go test -tags sqlite_fts5 -v -timeout 0 ./benchmarks/ -run TestLongMemEvalStudy \
    > "$LOG_DIR/$shard.log" 2>&1 &
  echo "launched $shard (pid $!) -> $LOG_DIR/$shard.log"
done
wait
echo "ALL SHARDS COMPLETE"
