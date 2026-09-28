#!/usr/bin/env bash
#
# Download the benchmark datasets shmem evaluates against.
#
# These are third-party corpora with their own licenses, so we do not
# redistribute them. Each is fetched into the path the benchmark tests already
# look for.
#
#   LongMemEval  MIT, (c) 2024 Di Wu   https://github.com/xiaowu0162/LongMemEval
#   LoCoMo       see upstream          https://github.com/snap-research/locomo
#
# Usage:
#   scripts/fetch-datasets.sh              # fetch everything missing
#   scripts/fetch-datasets.sh longmemeval  # fetch just one
#
# Every benchmark test skips cleanly when its dataset is absent, so running
# this is optional unless you are actually running the benchmarks.

set -euo pipefail
cd "$(dirname "$0")/.."

LME_DIR=data/longmemeval
LME_FILE="$LME_DIR/longmemeval_oracle.json"
LME_URL=https://huggingface.co/datasets/xiaowu0162/longmemeval/resolve/main/longmemeval_oracle.json

fetch() {
  url=$1; out=$2
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    wget -q "$url" -O "$out"
  else
    echo "fetch-datasets: need curl or wget" >&2; exit 1
  fi
}

fetch_longmemeval() {
  if [ -f "$LME_FILE" ]; then
    echo "longmemeval: already present at $LME_FILE"
    return
  fi
  echo "longmemeval: fetching (~15 MB)..."
  mkdir -p "$LME_DIR"
  fetch "$LME_URL" "$LME_FILE.tmp"
  mv "$LME_FILE.tmp" "$LME_FILE"
  # Ship the upstream license alongside the data so the copy on disk carries
  # its own terms.
  cat > "$LME_DIR/LICENSE" <<'LIC'
LongMemEval is distributed under the MIT License.

Copyright (c) 2024 Di Wu

Upstream: https://github.com/xiaowu0162/LongMemEval
Paper:    https://arxiv.org/abs/2410.10813

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
LIC
  echo "longmemeval: done -> $LME_FILE"
}

case "${1:-all}" in
  all|longmemeval) fetch_longmemeval ;;
  *) echo "fetch-datasets: unknown dataset '$1' (known: longmemeval)" >&2; exit 1 ;;
esac

echo
echo "LoCoMo is not fetched automatically — see https://github.com/snap-research/locomo"
echo "and set LOCOMO_PATH, or place locomo10.json in the repo root."
