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
#   scripts/fetch-datasets.sh longmemeval  # both LongMemEval corpora
#   scripts/fetch-datasets.sh oracle       # just the small one
#   scripts/fetch-datasets.sh s            # just the long-haystack one
#   scripts/fetch-datasets.sh --check      # verify the URLs without downloading
#
# --check exists because this script was broken for roughly a year and nothing
# noticed. Upstream renamed longmemeval_oracle.json to longmemeval_oracle on
# 2024-11-07, the fetch started 404ing, and CI stayed green throughout: every
# benchmark test skips cleanly when its dataset is absent, so a dataset that
# can no longer be downloaded looks exactly like a dataset nobody asked for.
#
# It issues HEAD requests only — a couple of KB, no corpus — and checks that
# each URL still resolves and still reports the size we pinned. That is enough
# to catch a rename, a withdrawal, or a corpus being replaced in place.
#
# Every benchmark test skips cleanly when its dataset is absent, so running
# this is optional unless you are actually running the benchmarks.
#
# Two LongMemEval corpora, and the difference decides what a number means:
#
#   longmemeval_oracle          15 MB   ~2 sessions per question. Only the
#                                       evidence, no distractors. A retrieval
#                                       system scores near its ceiling here
#                                       because there is nothing to retrieve
#                                       past. This is what the model
#                                       leaderboard uses, deliberately: it
#                                       holds retrieval constant so the reader
#                                       is the only variable.
#   longmemeval_s_cleaned      265 MB   ~48 sessions, median 491 turns per
#                                       question, evidence buried in
#                                       distractors. What the paper reports on
#                                       and what every published shmem
#                                       RETRIEVAL number uses.
#
# Both come from the authors' CURRENT release, `longmemeval-cleaned`:
#
#   [2025/09] We have further cleaned up the history sessions to prevent
#             interference on answer correctness.
#
# That is why the file is named _s_cleaned and not _s. The older repo
# (xiaowu0162/longmemeval, 2024-10) is SUPERSEDED: its _s still contains 623
# empty sessions and 15 distractor sessions the authors later removed for
# interfering with answer correctness, and measured on shmem those 15 cost
# three questions out of the fourteen they touch. Fetching from it would
# quietly produce numbers against a retired dataset, so this script does not
# offer it, and the harness flags its digest as superseded if it sees it.
#
# Quoting a number without naming the corpus it came from is the easiest way
# to mislead, including yourself, so the harness records the corpus name and
# SHA-256 in every result file.
#
# Upstream serves these at their plain names; the oracle file is byte-identical
# in both repos, so only _s actually changed.

set -euo pipefail
cd "$(dirname "$0")/.."

LME_DIR=data/longmemeval
LME_BASE=https://huggingface.co/datasets/xiaowu0162/longmemeval-cleaned/resolve/main

# The cleaned release has not changed since it was published on 2025-09-19.
# A mismatch means the corpus moved under us and every number measured against
# it needs rechecking.
ORACLE_SHA=821a2034d219ab45846873dd14c14f12cfe7776e73527a483f9dac095d38620c
ORACLE_BYTES=15388478
S_SHA=d6f21ea9d60a0d56f34a05b609c79c88a451d2ae03597821ea3d5a9678c3a442
S_BYTES=277383467

fetch() {
  url=$1; out=$2
  if command -v curl >/dev/null 2>&1; then
    curl -fL --progress-bar "$url" -o "$out"
  elif command -v wget >/dev/null 2>&1; then
    # BusyBox wget (Alpine and other minimal images) has no --show-progress and
    # exits non-zero on an unrecognized option, which under `set -e` would end
    # the run. A progress bar is not worth failing the download over.
    if wget --help 2>&1 | grep -q -- --show-progress; then
      wget -q --show-progress "$url" -O "$out"
    else
      wget -q "$url" -O "$out"
    fi
  else
    echo "fetch-datasets: need curl or wget" >&2; exit 1
  fi
}

sha256_of() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | cut -d' ' -f1
  elif command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | cut -d' ' -f1
  else
    echo "" # no checksum tool; verification is skipped, not failed
  fi
}

size_of() {
  wc -c < "$1" | tr -d ' '
}

# verify FILE EXPECTED_SHA EXPECTED_BYTES -- returns non-zero on mismatch.
verify() {
  file=$1; want_sha=$2; want_bytes=$3
  got_bytes=$(size_of "$file")
  if [ "$got_bytes" != "$want_bytes" ]; then
    echo "  size mismatch: got $got_bytes bytes, expected $want_bytes" >&2
    return 1
  fi
  got_sha=$(sha256_of "$file")
  if [ -z "$got_sha" ]; then
    echo "  (no shasum/sha256sum found — checksum not verified)"
    return 0
  fi
  if [ "$got_sha" != "$want_sha" ]; then
    echo "  checksum mismatch:" >&2
    echo "    got      $got_sha" >&2
    echo "    expected $want_sha" >&2
    return 1
  fi
  return 0
}

# fetch_corpus NAME REMOTE LOCAL SHA BYTES HUMAN_SIZE
fetch_corpus() {
  name=$1; remote=$2; local_name=$3; want_sha=$4; want_bytes=$5; human=$6
  dest="$LME_DIR/$local_name"

  if [ -f "$dest" ]; then
    echo "longmemeval/$name: present, verifying against upstream"
    if verify "$dest" "$want_sha" "$want_bytes"; then
      echo "  ok — $dest"
    else
      echo "longmemeval/$name: the file on disk is NOT upstream's." >&2
      echo "  Delete it and re-run to replace it with the canonical corpus," >&2
      echo "  or keep it and know that results from it are not comparable." >&2
      return 1
    fi
    return 0
  fi

  echo "longmemeval/$name: fetching ($human)..."
  mkdir -p "$LME_DIR"
  fetch "$LME_BASE/$remote" "$dest.tmp"
  if ! verify "$dest.tmp" "$want_sha" "$want_bytes"; then
    rm -f "$dest.tmp"
    echo "longmemeval/$name: download did not match upstream; removed." >&2
    return 1
  fi
  mv "$dest.tmp" "$dest"
  echo "longmemeval/$name: done -> $dest"
}

write_license() {
  mkdir -p "$LME_DIR"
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
}

fetch_oracle() {
  fetch_corpus oracle longmemeval_oracle.json longmemeval_oracle.json \
    "$ORACLE_SHA" "$ORACLE_BYTES" "~15 MB"
  write_license
}

fetch_s() {
  fetch_corpus s longmemeval_s_cleaned.json longmemeval_s_cleaned.json \
    "$S_SHA" "$S_BYTES" "~265 MB"
  write_license
}

# check_url NAME REMOTE EXPECTED_BYTES -- HEAD only, no download.
check_url() {
  name=$1; remote=$2; want_bytes=$3
  url="$LME_BASE/$remote"

  if ! command -v curl >/dev/null 2>&1; then
    echo "fetch-datasets: --check needs curl" >&2
    return 1
  fi

  # -L so we land on the CDN response that carries the real size; HF answers
  # the first request with a small redirect pointer. Take the LAST status and
  # content-length in the chain. Header names are case-insensitive, so
  # lowercase before matching rather than relying on gawk's IGNORECASE.
  headers=$(curl -sIL --max-time 60 "$url" 2>/dev/null | tr -d '\r' | tr '[:upper:]' '[:lower:]')
  if [ -z "$headers" ]; then
    echo "  $name: FAILED — no response from $url" >&2
    return 1
  fi

  status=$(printf '%s\n' "$headers" | awk '/^http\//{s=$2} END{print s}')
  length=$(printf '%s\n' "$headers" | awk '/^content-length:/{l=$2} END{print l}')

  if [ "$status" != "200" ]; then
    echo "  $name: FAILED — HTTP $status for $url" >&2
    echo "    The corpus moved or was withdrawn. Check the authors' README:" >&2
    echo "    https://github.com/xiaowu0162/LongMemEval" >&2
    return 1
  fi
  if [ "$length" != "$want_bytes" ]; then
    echo "  $name: FAILED — upstream reports $length bytes, we pinned $want_bytes" >&2
    echo "    The corpus was replaced in place. Every number measured against" >&2
    echo "    the pinned digest needs rechecking before the pin is updated." >&2
    return 1
  fi
  echo "  $name: ok — HTTP 200, $length bytes as pinned"
}

check_urls() {
  echo "fetch-datasets: checking upstream URLs (HEAD only, no download)"
  rc=0
  check_url oracle longmemeval_oracle.json "$ORACLE_BYTES" || rc=1
  check_url s longmemeval_s_cleaned.json "$S_BYTES" || rc=1
  if [ "$rc" -ne 0 ]; then
    echo "fetch-datasets: upstream does not match what this script expects." >&2
    return 1
  fi
  echo "fetch-datasets: upstream is as expected"
}

case "${1:-all}" in
  --check|check)
    # No trailer: this mode is for CI, and the LoCoMo note is advice for humans
    # who are about to run benchmarks.
    check_urls
    exit $?
    ;;
  all|longmemeval) fetch_oracle; fetch_s ;;
  oracle)          fetch_oracle ;;
  s|longmemeval_s) fetch_s ;;
  *)
    echo "fetch-datasets: unknown dataset '$1' (known: longmemeval, oracle, s, --check)" >&2
    exit 1
    ;;
esac

echo
echo "LoCoMo is not fetched automatically — see https://github.com/snap-research/locomo"
echo "and set LOCOMO_PATH, or place locomo10.json in the repo root."
